package logrus_test

import (
	"bufio"
	"fmt"
	"log"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func ExampleLogger_Writer_httpServer() {
	logger := logrus.New()
	w := logger.Writer()
	defer w.Close()

	srv := http.Server{
		// create a stdlib log.Logger that writes to
		// logrus.Logger.
		ErrorLog: log.New(w, "", 0),
	}

	if err := srv.ListenAndServe(); err != nil {
		logger.Fatal(err)
	}
}

func ExampleLogger_Writer_stdlib() {
	logger := logrus.New()
	logger.Formatter = &logrus.JSONFormatter{}

	// Use logrus for standard log output
	// Note that `log` here references stdlib's log
	// Not logrus imported under the name `log`.
	log.SetOutput(logger.Writer())
}

// levelMessageFormatter renders every entry as "<level>|<message>" so the
// writer tests can assert both the level and the exact message that the
// Writer produced, without formatter quoting interfering with long input.
type levelMessageFormatter struct{}

func (levelMessageFormatter) Format(entry *logrus.Entry) ([]byte, error) {
	return []byte(entry.Level.String() + "|" + entry.Message + "\n"), nil
}

// writerLines collects one string per log entry written by a Logger. It is
// buffered so writes never block on a test that is still draining it.
type writerLines chan string

func (w writerLines) Write(p []byte) (int, error) {
	w <- strings.TrimSuffix(string(p), "\n")
	return len(p), nil
}

func newWriterTestLogger(t *testing.T) (*logrus.Logger, writerLines) {
	t.Helper()
	lines := make(writerLines, 256)
	logger := logrus.New()
	logger.Formatter = levelMessageFormatter{}
	logger.SetOutput(lines)
	return logger, lines
}

func readWriterEntry(t *testing.T, lines writerLines) (logrus.Level, string) {
	t.Helper()
	var entry string
	select {
	case entry = <-lines:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a log entry from Writer")
	}
	parts := strings.SplitN(entry, "|", 2)
	require.Len(t, parts, 2, "unexpected formatted entry: %q", entry)
	level, err := logrus.ParseLevel(parts[0])
	require.NoError(t, err)
	return level, parts[1]
}

// collectLine reads Writer output until the concatenation equals want, and
// returns the individual entries it took. It fails if the Writer produced more
// or less than want, or if an entry is longer than the scanner token limit.
func collectLine(t *testing.T, lines writerLines, level logrus.Level, want string) []string {
	t.Helper()
	var got strings.Builder
	var chunks []string
	for got.Len() < len(want) {
		gotLevel, msg := readWriterEntry(t, lines)
		require.Equal(t, level, gotLevel)
		require.NotEmpty(t, msg, "unexpected empty entry while reading an oversized line")
		require.LessOrEqual(t, len(msg), bufio.MaxScanTokenSize)
		got.WriteString(msg)
		chunks = append(chunks, msg)
	}
	require.Equal(t, want, got.String())
	return chunks
}

// TestWriterOversizedLineKeepsLogging is a regression test for the Writer
// scanner giving up with bufio.ErrTooLong on a line longer than 64KB. That
// error used to end the scanner goroutine, which closed the pipe reader: the
// offending Write returned io.ErrClosedPipe (which the child process feeding
// the Writer reports as a closed pipe) and every following log line was
// silently lost.
func TestWriterOversizedLineKeepsLogging(t *testing.T) {
	huge := strings.Repeat("A", bufio.MaxScanTokenSize*2+123)
	logger, lines := newWriterTestLogger(t)
	w := logger.Writer()
	defer w.Close()

	payload := "before\n" + huge + "\nafter\n"
	n, err := w.Write([]byte(payload))
	require.NoError(t, err, "writing an oversized line must not break the Writer")
	require.Equal(t, len(payload), n)

	level, msg := readWriterEntry(t, lines)
	require.Equal(t, logrus.InfoLevel, level)
	require.Equal(t, "before", msg)

	chunks := collectLine(t, lines, logrus.InfoLevel, huge)
	require.Len(t, chunks, 3, "oversized line should be logged in 64KB chunks")

	level, msg = readWriterEntry(t, lines)
	require.Equal(t, logrus.InfoLevel, level)
	require.Equal(t, "after", msg)

	// Every line written after the oversized one must still be logged.
	for i := 0; i < 50; i++ {
		line := fmt.Sprintf("after-%d", i)
		n, err := w.Write([]byte(line + "\n"))
		require.NoError(t, err, "Writer must keep accepting writes after an oversized line")
		require.Equal(t, len(line)+1, n)
		level, msg := readWriterEntry(t, lines)
		require.Equal(t, logrus.InfoLevel, level)
		require.Equal(t, line, msg)
	}
}

// TestWriterOversizedLineWithoutNewline reproduces the reported failure
// exactly: the child process emits one oversized line with no trailing
// newline. Before the fix the scanner hit ErrTooLong on the full buffer, closed
// the pipe, and both this Write and every later Write failed with
// io.ErrClosedPipe while the rest of the audit log was lost.
func TestWriterOversizedLineWithoutNewline(t *testing.T) {
	huge := strings.Repeat("E", bufio.MaxScanTokenSize*3+321)
	logger, lines := newWriterTestLogger(t)
	w := logger.Writer()
	defer w.Close()

	n, err := w.Write([]byte(huge))
	require.NoError(t, err, "an oversized line without a newline must not break the Writer")
	require.Equal(t, len(huge), n)

	// The full buffer is logged in 64KB chunks while the rest of the line
	// is still pending; the tail is only flushed once the line ends.
	var got strings.Builder
	for got.Len() < bufio.MaxScanTokenSize*3 {
		level, msg := readWriterEntry(t, lines)
		require.Equal(t, logrus.InfoLevel, level)
		require.Equal(t, bufio.MaxScanTokenSize, len(msg))
		got.WriteString(msg)
	}
	require.Equal(t, huge[:bufio.MaxScanTokenSize*3], got.String())

	// The newline that eventually terminates the line flushes the tail,
	// and a normal line after it must still be logged.
	n, err = w.Write([]byte("\nafter-no-newline-case\n"))
	require.NoError(t, err)
	require.Equal(t, len("\nafter-no-newline-case\n"), n)

	level, msg := readWriterEntry(t, lines)
	require.Equal(t, logrus.InfoLevel, level)
	require.Equal(t, huge[bufio.MaxScanTokenSize*3:], msg)

	level, msg = readWriterEntry(t, lines)
	require.Equal(t, logrus.InfoLevel, level)
	require.Equal(t, "after-no-newline-case", msg)

	for i := 0; i < 20; i++ {
		line := fmt.Sprintf("tail-%d", i)
		_, err := w.Write([]byte(line + "\n"))
		require.NoError(t, err)
		level, msg := readWriterEntry(t, lines)
		require.Equal(t, logrus.InfoLevel, level)
		require.Equal(t, line, msg)
	}
}

// TestWriterOversizedLineEndingOnChunkBoundary makes sure a line whose content
// ends exactly at a 64KB boundary is not followed by a spurious empty entry
// for the newline that terminates it.
func TestWriterOversizedLineEndingOnChunkBoundary(t *testing.T) {
	exact := strings.Repeat("C", bufio.MaxScanTokenSize*2)
	logger, lines := newWriterTestLogger(t)
	w := logger.Writer()
	defer w.Close()

	_, err := w.Write([]byte(exact + "\n"))
	require.NoError(t, err)

	chunks := collectLine(t, lines, logrus.InfoLevel, exact)
	require.Len(t, chunks, 2)

	// The next entry must be the next real line: if the newline that ended
	// the oversized line had been logged, an empty entry would come first.
	_, err = w.Write([]byte("next-line\n"))
	require.NoError(t, err)
	level, msg := readWriterEntry(t, lines)
	require.Equal(t, logrus.InfoLevel, level)
	require.Equal(t, "next-line", msg)
}

// TestWriterLevelOversizedLine covers the leveled variants, which share the
// same scanner.
func TestWriterLevelOversizedLine(t *testing.T) {
	huge := strings.Repeat("B", bufio.MaxScanTokenSize+7)
	logger, lines := newWriterTestLogger(t)
	w := logger.WriterLevel(logrus.WarnLevel)
	defer w.Close()

	n, err := w.Write([]byte(huge + "\n"))
	require.NoError(t, err, "writing an oversized line must not break WriterLevel")
	require.Equal(t, len(huge)+1, n)

	chunks := collectLine(t, lines, logrus.WarnLevel, huge)
	require.Len(t, chunks, 2)

	_, err = w.Write([]byte("still-warned\n"))
	require.NoError(t, err)
	level, msg := readWriterEntry(t, lines)
	require.Equal(t, logrus.WarnLevel, level)
	require.Equal(t, "still-warned", msg)
}

// TestEntryWriterLevelOversizedLine covers Entry.WriterLevel.
func TestEntryWriterLevelOversizedLine(t *testing.T) {
	huge := strings.Repeat("D", bufio.MaxScanTokenSize+7)
	logger, lines := newWriterTestLogger(t)
	w := logger.WithField("audit", true).WriterLevel(logrus.ErrorLevel)
	defer w.Close()

	n, err := w.Write([]byte(huge + "\n"))
	require.NoError(t, err, "writing an oversized line must not break Entry.WriterLevel")
	require.Equal(t, len(huge)+1, n)

	chunks := collectLine(t, lines, logrus.ErrorLevel, huge)
	require.Len(t, chunks, 2)

	_, err = w.Write([]byte("still-error\n"))
	require.NoError(t, err)
	level, msg := readWriterEntry(t, lines)
	require.Equal(t, logrus.ErrorLevel, level)
	require.Equal(t, "still-error", msg)
}

// TestWriterKeepsShortLinesSeparate guards the splitter against merging
// consecutive short lines into a chunk.
func TestWriterKeepsShortLinesSeparate(t *testing.T) {
	logger, lines := newWriterTestLogger(t)
	w := logger.Writer()
	defer w.Close()

	for i := 0; i < 10; i++ {
		_, err := w.Write([]byte("bar\nfoo\n"))
		require.NoError(t, err)
		for _, want := range []string{"bar", "foo"} {
			level, msg := readWriterEntry(t, lines)
			require.Equal(t, logrus.InfoLevel, level)
			require.Equal(t, want, msg)
		}
	}
}
