package logrus

import (
	"bufio"
	"bytes"
	"io"
	"runtime"
)

// writerChunkSize bounds how much of a single line is buffered by the
// goroutine that reads from a Writer. Longer lines are logged in pieces of at
// most this size instead of failing the read, so a writer can never be
// silenced by a single oversized line.
const writerChunkSize = bufio.MaxScanTokenSize

// Writer at INFO level. See WriterLevel for details.
func (logger *Logger) Writer() *io.PipeWriter {
	return logger.WriterLevel(InfoLevel)
}

// WriterLevel returns an io.Writer that can be used to write arbitrary text to
// the logger at the given log level. Each line written to the writer will be
// printed in the usual way using formatters and hooks. The writer is part of an
// io.Pipe and it is the callers responsibility to close the writer when done.
// This can be used to override the standard library logger easily.
//
// Lines longer than bufio.MaxScanTokenSize are not dropped: they are split
// into chunks of at most bufio.MaxScanTokenSize bytes and each chunk is
// logged as a separate entry.
func (logger *Logger) WriterLevel(level Level) *io.PipeWriter {
	return NewEntry(logger).WriterLevel(level)
}

func (entry *Entry) Writer() *io.PipeWriter {
	return entry.WriterLevel(InfoLevel)
}

func (entry *Entry) WriterLevel(level Level) *io.PipeWriter {
	reader, writer := io.Pipe()

	var printFunc func(args ...interface{})

	switch level {
	case TraceLevel:
		printFunc = entry.Trace
	case DebugLevel:
		printFunc = entry.Debug
	case InfoLevel:
		printFunc = entry.Info
	case WarnLevel:
		printFunc = entry.Warn
	case ErrorLevel:
		printFunc = entry.Error
	case FatalLevel:
		printFunc = entry.Fatal
	case PanicLevel:
		printFunc = entry.Panic
	default:
		printFunc = entry.Print
	}

	go entry.writerScanner(reader, printFunc)
	runtime.SetFinalizer(writer, writerFinalizer)

	return writer
}

func (entry *Entry) writerScanner(reader *io.PipeReader, printFunc func(args ...interface{})) {
	scanner := bufio.NewScanner(reader)
	// bufio.NewScanner refuses to return a token longer than
	// bufio.MaxScanTokenSize and stops scanning with ErrTooLong. That error
	// used to end this goroutine, which then closed the pipe reader, so every
	// later write from a child process failed with io.ErrClosedPipe and every
	// later log line was lost. Allow the scanner to reach a full buffer and
	// split over-long lines ourselves instead.
	scanner.Buffer(make([]byte, writerChunkSize), writerChunkSize)
	scanner.Split(newWriterSplitFunc())

	for scanner.Scan() {
		printFunc(scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		entry.Errorf("Error while reading from Writer: %s", err)
	}
	reader.Close()
}

// newWriterSplitFunc returns a bufio.SplitFunc for Writer's scanner. It behaves
// like bufio.ScanLines, except that a line which grows past writerChunkSize
// without a newline is returned in writerChunkSize pieces. The pieces are
// logged as separate entries, but their concatenation is the original line.
//
// The returned function is stateful: the state tracks whether the previous
// token was a mid-line chunk, so that the newline terminating such a line
// does not produce a spurious empty entry and back-to-back short lines are
// never merged into one chunk. Each Writer must use its own instance.
func newWriterSplitFunc() bufio.SplitFunc {
	midLine := false

	return func(data []byte, atEOF bool) (advance int, token []byte, err error) {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line := dropCR(data[:i])
			if midLine {
				midLine = false
				if len(line) == 0 {
					// The over-long line ended exactly at the previous
					// chunk boundary; consume this newline without
					// logging an empty entry for it.
					return i + 1, nil, nil
				}
			}
			return i + 1, line, nil
		}
		if atEOF {
			if len(data) == 0 {
				return 0, nil, nil
			}
			midLine = false
			return len(data), dropCR(data), nil
		}
		if len(data) >= writerChunkSize {
			// No newline yet and the buffer is full: emit a chunk and
			// keep scanning the rest of the line.
			midLine = true
			return len(data), data, nil
		}
		return 0, nil, nil
	}
}

// dropCR drops a terminal \r from the data, mirroring bufio's ScanLines.
func dropCR(data []byte) []byte {
	if len(data) > 0 && data[len(data)-1] == '\r' {
		return data[:len(data)-1]
	}
	return data
}

func writerFinalizer(writer *io.PipeWriter) {
	writer.Close()
}
