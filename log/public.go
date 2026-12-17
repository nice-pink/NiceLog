package log

import (
	"os"
	"strings"
	"sync"
	"time"

	"github.com/nice-pink/NiceLog/log/config"
)

// And just go global.
var defaultLogger *logger

type logger struct {
	mu   sync.Mutex
	cfg  *config.Config
	sink *sink // http and ndjson remote logging, see sink.go
}

func newLogger() *logger {
	l := &logger{
		mu:  sync.Mutex{},
		cfg: config.DefaultConfig(),
	}
	if strings.EqualFold(os.Getenv("NICELOG_FORMAT"), "json") {
		l.cfg.Format = config.FormatJSON
	}
	return l
}

func init() {
	defaultLogger = newLogger()
}

/*** configure ***/

// prefix
func SetPrefix(prefix string) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.cfg.Prefix = prefix
}

// log level

func SetLogLevelDebug() {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.cfg.LogLevel = config.LLDebug
}

func SetLogLevelInfo() {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.cfg.LogLevel = config.LLInfo
}

func SetLogLevelWarn() {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.cfg.LogLevel = config.LLWarn
}

func SetLogLevelError() {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.cfg.LogLevel = config.LLError
}

func SetLogLevelCritical() {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.cfg.LogLevel = config.LLCritical
}

// stdout format

// Format is the output format of stdout, see SetFormat.
type Format = config.Format

const (
	// FormatText is the default: "<color>LEVEL:<reset> message".
	FormatText = config.FormatText
	// FormatJSON writes one json line per log call with the message, severity and timestamp under
	// the configured Keys and the data and common data merged at the top level, without ANSI codes.
	// The timestamp is RFC 3339 with nanoseconds in UTC. The remote sinks get the same record.
	// NICELOG_FORMAT=json selects it at start without code.
	FormatJSON = config.FormatJSON
)

func SetFormat(format Format) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.cfg.Format = format
}

// timestamp

func SetLogTimestamp(logTimestamp bool) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.cfg.LogTimestamp = logTimestamp
}

func SetTimeFormat(timeFormat string) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.cfg.TimeFormat = timeFormat
}

func SetIsUtc(isUtc bool) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.cfg.IsUtc = isUtc
}

// keys

func SetKeys(keys config.Keys) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.cfg.Keys = keys
}

// common data

func SetCommonData(commonData map[string]any) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.cfg.CommonData = commonData
}

// connect to remote log sink

type Connection struct {
	Address     string
	Protocol    string
	StreamName  string
	Timeout     time.Duration
	ContentType string

	// The fields below tune the http and ndjson protocols; a zero value takes the default.

	// BatchSize is the number of ndjson lines sent in one request (default 100).
	BatchSize int
	// FlushInterval is how long a partial ndjson batch waits before it is sent (default 1s).
	FlushInterval time.Duration
	// QueueSize is how many lines may wait for a worker (default 10000). A full queue drops the
	// newest line instead of blocking the caller, see Dropped.
	QueueSize int
	// HTTPTimeout is the timeout of one request (default 5s).
	HTTPTimeout time.Duration
}

func Connect(cfg Connection) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	connectionConfig := config.GetConnectionConfig(cfg.Address, cfg.Protocol, cfg.StreamName, cfg.ContentType, cfg.Timeout)
	if shouldInitHttpClient(cfg) {
		defaultLogger.cfg.Connection = connectionConfig
		old := defaultLogger.sink
		defaultLogger.sink = newSink(sinkOptions{
			Batch:         cfg.Protocol == "ndjson",
			BatchSize:     cfg.BatchSize,
			FlushInterval: cfg.FlushInterval,
			QueueSize:     cfg.QueueSize,
			HTTPTimeout:   cfg.HTTPTimeout,
			ContentType:   cfg.ContentType,
		})
		if old != nil {
			// Lines already accepted by the previous connection are still delivered.
			go old.close(flushTimeout)
		}
	} else {
		defaultLogger.connect(connectionConfig)
	}
}

// flushTimeout bounds Flush and Close.
const flushTimeout = 5 * time.Second

// Flush sends everything the http or ndjson connection has accepted so far, waiting at most five
// seconds. Call it before the process exits, otherwise the last lines (up to one flush interval) are
// lost. It reports whether the queue drained. Without such a connection it returns true.
func Flush() bool {
	defaultLogger.mu.Lock()
	s := defaultLogger.sink
	defaultLogger.mu.Unlock()
	if s == nil {
		return true
	}
	return s.flush(flushTimeout)
}

// Close flushes like Flush and stops the connection's workers. Lines logged afterwards are not sent.
func Close() bool {
	defaultLogger.mu.Lock()
	s := defaultLogger.sink
	defaultLogger.sink = nil
	defaultLogger.mu.Unlock()
	if s == nil {
		return true
	}
	return s.close(flushTimeout)
}

// Dropped is the number of remote log lines dropped because the queue was full or the connection was
// closed. Delivery failures are counted separately and not retried.
func Dropped() uint64 {
	defaultLogger.mu.Lock()
	s := defaultLogger.sink
	defaultLogger.mu.Unlock()
	if s == nil {
		return 0
	}
	return s.dropped.Load()
}

func shouldInitHttpClient(cfg Connection) bool {
	return cfg.Protocol == "http" || cfg.Protocol == "ndjson"
}

/*** log ***/

func Verbose(logs ...any) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.verbose(logs...)
}

func VerboseD(data map[string]any, logs ...any) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.verboseD(data, logs...)
}

func Debug(logs ...any) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.debug(logs...)
}

func DebugD(data map[string]any, logs ...any) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.debugD(data, logs...)
}

func Info(logs ...any) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.info(logs...)
}

func InfoD(data map[string]any, logs ...any) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.infoD(data, logs...)
}

func Warn(logs ...any) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.warn(logs...)
}

func WarnD(data map[string]any, logs ...any) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.warnD(data, logs...)
}

func Error(logs ...any) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.error(logs...)
}

func ErrorD(data map[string]any, logs ...any) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.errorD(data, logs...)
}

func Critical(logs ...any) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.critical(logs...)
}

func CriticalD(data map[string]any, logs ...any) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.criticalD(data, logs...)
}

// special

func LogString(logs ...any) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.logString(logs...)
}

func Success(logs ...any) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.success(logs...)
}

func SuccessD(data map[string]any, logs ...any) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.successD(data, logs...)
}

// std

func Print(logs ...any) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.print(logs...)
}

func Println(logs ...any) {
	defaultLogger.mu.Lock()
	defer defaultLogger.mu.Unlock()
	defaultLogger.println(logs...)
}
