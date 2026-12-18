package logger

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/op/go-logging"
)

type logEntry struct {
	time  string
	level logging.Level
	log   string
}

// maxBufferedLog is the most bytes one entry of logBuffer may hold. The
// buffer only counts entries, and a line can carry text of any length taken
// from a request, a proxy peer or a remote server's answer.
const maxBufferedLog = 4096

var (
	logger *logging.Logger

	// bufferMu guards logBuffer. Every cron job, HTTP handler and sing-box
	// connection goroutine appends to it, while GetLogs reads it from the
	// /logs endpoint -- an unsynchronised append against the re-slice below
	// can hand the reader a stale header and an out-of-range index.
	bufferMu  sync.Mutex
	logBuffer []logEntry
)

func InitLogger(level logging.Level) {
	newLogger := logging.MustGetLogger("s-ui")
	var err error
	var backend logging.Backend
	var format logging.Formatter

	_, inContainer := os.LookupEnv("container")
	if !inContainer {
		if _, statErr := os.Stat("/.dockerenv"); statErr == nil {
			inContainer = true
		}
	}
	if inContainer {
		backend = logging.NewLogBackend(os.Stderr, "", 0)
		format = logging.MustStringFormatter(`%{time:2006/01/02 15:04:05} %{level} - %{message}`)
	} else {
		backend, err = logging.NewSyslogBackend("")
		if err != nil {
			fmt.Println("Unable to use syslog: " + err.Error())
			backend = logging.NewLogBackend(os.Stderr, "", 0)
		}
		if err != nil {
			format = logging.MustStringFormatter(`%{time:2006/01/02 15:04:05} %{level} - %{message}`)
		} else {
			format = logging.MustStringFormatter(`%{level} - %{message}`)
		}
	}

	backendFormatter := logging.NewBackendFormatter(backend, singleLineFormatter{format})
	backendLeveled := logging.AddModuleLevel(backendFormatter)
	backendLeveled.SetLevel(level, "s-ui")
	newLogger.SetBackend(backendLeveled)

	logger = newLogger
}

// SingleLine returns s in a form that fits on one line of a log. Part of an
// entry is often text picked by a proxy peer or an HTTP client (the user name
// and password of a rejected sign-in, a hostname, a request path). A line
// break in there would look like the start of the next entry, and an escape
// sequence would be obeyed by the terminal the log is shown in. So every
// control character except tab, and the Unicode line and paragraph
// separators, is spelled out as a Go escape (\n, \x1b, \u2028), and a byte
// that is not valid UTF-8 is replaced by U+FFFD. Line breaks at the very end
// are removed: common.NewError appends one to every error text, and it was
// never visible in any output.
func SingleLine(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimRight(s, "\r\n") {
		if unicode.IsControl(r) && r != '\t' || r == '\u2028' || r == '\u2029' {
			quoted := strconv.QuoteRune(r)
			b.WriteString(quoted[1 : len(quoted)-1])
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// singleLineFormatter applies SingleLine to each line the syslog or stderr
// backend is about to write.
type singleLineFormatter struct {
	logging.Formatter
}

func (f singleLineFormatter) Format(calldepth int, r *logging.Record, output io.Writer) error {
	var line bytes.Buffer
	if err := f.Formatter.Format(calldepth+1, r, &line); err != nil {
		return err
	}
	_, err := io.WriteString(output, SingleLine(line.String()))
	return err
}

func GetLogger() *logging.Logger {
	return logger
}

func Debug(args ...interface{}) {
	logger.Debug(args...)
	addToBuffer("DEBUG", fmt.Sprint(args...))
}

func Debugf(format string, args ...interface{}) {
	logger.Debugf(format, args...)
	addToBuffer("DEBUG", fmt.Sprintf(format, args...))
}

func Info(args ...interface{}) {
	logger.Info(args...)
	addToBuffer("INFO", fmt.Sprint(args...))
}

func Infof(format string, args ...interface{}) {
	logger.Infof(format, args...)
	addToBuffer("INFO", fmt.Sprintf(format, args...))
}

func Warning(args ...interface{}) {
	logger.Warning(args...)
	addToBuffer("WARNING", fmt.Sprint(args...))
}

func Warningf(format string, args ...interface{}) {
	logger.Warningf(format, args...)
	addToBuffer("WARNING", fmt.Sprintf(format, args...))
}

func Error(args ...interface{}) {
	logger.Error(args...)
	addToBuffer("ERROR", fmt.Sprint(args...))
}

func Errorf(format string, args ...interface{}) {
	logger.Errorf(format, args...)
	addToBuffer("ERROR", fmt.Sprintf(format, args...))
}

func addToBuffer(level string, newLog string) {
	t := time.Now()
	logLevel, _ := logging.LogLevel(level)
	if len(newLog) > maxBufferedLog {
		// The concatenation makes a new string. Slicing alone would share
		// the memory of the whole line and keep it alive with the entry.
		newLog = strings.ToValidUTF8(newLog[:maxBufferedLog], "") + "..."
	}

	bufferMu.Lock()
	defer bufferMu.Unlock()

	if len(logBuffer) >= 10240 {
		logBuffer = logBuffer[1:]
	}
	logBuffer = append(logBuffer, logEntry{
		time:  t.Format("2006/01/02 15:04:05"),
		level: logLevel,
		log:   SingleLine(newLog),
	})
}

func GetLogs(c int, level string) []string {
	var output []string
	logLevel, _ := logging.LogLevel(level)

	bufferMu.Lock()
	defer bufferMu.Unlock()

	// `len(output) < c`, not `<=`: the old condition was still true when the
	// slice already held c entries, so every call returned one more line than
	// the caller asked for.
	for i := len(logBuffer) - 1; i >= 0 && len(output) < c; i-- {
		if logBuffer[i].level <= logLevel {
			output = append(output, fmt.Sprintf("%s %s - %s", logBuffer[i].time, logBuffer[i].level, logBuffer[i].log))
		}
	}
	return output
}
