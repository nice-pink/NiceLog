package log

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/nice-pink/NiceLog/log/config"
)

// leveled logs at a level; severity is the value of the severity key in structured output.
func (l *logger) leveled(lv config.LogLevel, color, severity string, data map[string]any, logs ...any) {
	if l.cfg.LogLevel > lv {
		return
	}
	l.emit(true, config.GetLogLevelPrefix(lv), color, severity, data, logs...)
}

func (l *logger) verbose(logs ...any) { l.verboseD(nil, logs...) }
func (l *logger) verboseD(data map[string]any, logs ...any) {
	l.leveled(config.LLVerbose, config.GetLogLevelColor(config.LLVerbose), "VERBOSE", data, logs...)
}

func (l *logger) debug(logs ...any) { l.debugD(nil, logs...) }
func (l *logger) debugD(data map[string]any, logs ...any) {
	l.leveled(config.LLDebug, config.GetLogLevelColor(config.LLDebug), "DEBUG", data, logs...)
}

func (l *logger) info(logs ...any) { l.infoD(nil, logs...) }
func (l *logger) infoD(data map[string]any, logs ...any) {
	l.leveled(config.LLInfo, config.GetLogLevelColor(config.LLInfo), "INFO", data, logs...)
}

func (l *logger) warn(logs ...any) { l.warnD(nil, logs...) }
func (l *logger) warnD(data map[string]any, logs ...any) {
	l.leveled(config.LLWarn, config.GetLogLevelColor(config.LLWarn), "WARN", data, logs...)
}

func (l *logger) error(logs ...any) { l.errorD(nil, logs...) }
func (l *logger) errorD(data map[string]any, logs ...any) {
	l.leveled(config.LLError, config.GetLogLevelColor(config.LLError), "ERROR", data, logs...)
}

func (l *logger) critical(logs ...any) { l.criticalD(nil, logs...) }
func (l *logger) criticalD(data map[string]any, logs ...any) {
	l.leveled(config.LLCritical, config.GetLogLevelColor(config.LLCritical), "CRITICAL", data, logs...)
}

// success prints as INFO in green and is sent as SUCCESS.
func (l *logger) success(logs ...any) { l.successD(nil, logs...) }
func (l *logger) successD(data map[string]any, logs ...any) {
	l.leveled(config.LLInfo, config.Green, "SUCCESS", data, logs...)
}

func (l *logger) logString(logs ...any) {
	if l.cfg.Format == config.FormatJSON {
		// same record for stdout and the remote sink, without severity
		l.emit(true, "STRING", config.Reset, "", nil, logs...)
		return
	}
	l.sendString(getMsg(logs...))
	l.printLog(true, "STRING", config.Reset, logs...)
}

func (l *logger) print(logs ...any)   { l.emit(false, "", config.Reset, "", nil, logs...) }
func (l *logger) println(logs ...any) { l.emit(true, "", config.Reset, "", nil, logs...) }

// emit writes one log call to stdout and to the remote sink. In json format both get the same
// record, so the field names are identical.
func (l *logger) emit(newline bool, label, color, severity string, data map[string]any, logs ...any) {
	msg := getMsg(logs...)
	if l.cfg.Format == config.FormatJSON {
		rec := l.buildRecord(msg, data, severity)
		l.writeJSON(rec)
		if l.cfg.Connection.Address != "" {
			l.dispatch(rec)
		}
		return
	}
	l.printLog(newline, label, color, logs...)
	l.sendJsonWithSeverity(msg, data, severity)
}

// buildRecord is the structured document of one log call. Precedence, lowest to highest: data of
// the call, common data, then the reserved message, severity and timestamp keys. A data or common
// key that clashes with a reserved key is kept under the key prefixed with "_" (repeated until
// free) instead of being dropped or overwriting the reserved value. Before this the data keys
// overwrote the reserved ones. The timestamp is RFC 3339 with nanoseconds in UTC in json format,
// otherwise TimeFormat/IsUtc apply.
func (l *logger) buildRecord(msg string, add map[string]any, severity string) map[string]any {
	k := l.cfg.Keys
	// The severity key is reserved even when this call has no severity, so data cannot fake one.
	reserved := map[string]bool{k.Message: true, k.Timestamp: true, k.Severity: true}
	rec := make(map[string]any, len(add)+len(l.cfg.CommonData)+3)
	// Plain keys of both sources first (common data wins over the call's data, as before), then
	// the clashing keys under their "_" names, so a renamed key never takes a name already in use.
	for _, src := range []map[string]any{add, l.cfg.CommonData} {
		for key, v := range src {
			if !reserved[key] {
				rec[key] = v
			}
		}
	}
	for _, src := range []map[string]any{add, l.cfg.CommonData} {
		for key, v := range src {
			if !reserved[key] {
				continue
			}
			for _, taken := rec[key]; reserved[key] || taken; _, taken = rec[key] {
				key = "_" + key
			}
			rec[key] = v
		}
	}
	rec[k.Message] = msg
	if severity != "" {
		rec[k.Severity] = severity
	}
	if l.cfg.Format == config.FormatJSON {
		rec[k.Timestamp] = time.Now().UTC().Format(time.RFC3339Nano)
	} else {
		rec[k.Timestamp] = l.getFormattedTimestamp()
	}
	return rec
}

// marshalRecord never fails: a value json cannot encode (channel, func, NaN, cycle) is replaced
// by its fmt.Sprint form, so the line is not lost.
func marshalRecord(rec map[string]any) []byte {
	if b, err := json.Marshal(rec); err == nil {
		return b
	}
	b, err := json.Marshal(sanitizeRecord(rec))
	if err != nil {
		b = []byte(`{}`)
	}
	return b
}

// sanitizeRecord returns rec, or a copy in which every value json cannot encode is its fmt.Sprint form.
func sanitizeRecord(rec map[string]any) map[string]any {
	if _, err := json.Marshal(rec); err == nil {
		return rec
	}
	safe := make(map[string]any, len(rec))
	for key, v := range rec {
		if _, err := json.Marshal(v); err != nil {
			v = fallbackString(v)
		}
		safe[key] = v
	}
	return safe
}

// fallbackString is the stand-in for a value json cannot encode. fmt.Sprint is used for what it
// cannot loop on (scalars, channels, funcs, Stringers and errors). A map, slice, struct or pointer
// is the likely cause of the failure when it contains itself, and fmt.Sprint of such a value
// overflows the stack, which no recover catches, so it gets its type name instead.
func fallbackString(v any) string {
	switch v.(type) {
	case fmt.Stringer, error:
		return fmt.Sprint(v)
	}
	switch reflect.ValueOf(v).Kind() {
	case reflect.Map, reflect.Slice, reflect.Array, reflect.Struct, reflect.Pointer, reflect.Interface:
		return fmt.Sprintf("<unmarshalable %T>", v)
	}
	return fmt.Sprint(v)
}

// writeJSON writes the record as one line with a single Write, so a line is never split.
func (l *logger) writeJSON(rec map[string]any) {
	os.Stdout.Write(append(marshalRecord(rec), '\n'))
}

// private

func (l *logger) connect(cfg config.ConnectionConfig) net.Conn {
	network := config.GetNetwork(cfg.Protocol)
	conn, err := net.Dial(network, cfg.Address)
	if err != nil {
		// Err(err, "dial to network", network, "address", l.Address)
		return nil
	}

	// update deadlines
	deadline := time.Now().Add(cfg.Timeout * time.Second)
	conn.SetDeadline(deadline)
	conn.SetWriteDeadline(deadline)
	conn.SetReadDeadline(deadline)

	return conn
}

func (l *logger) sendJsonWithSeverity(msg string, add map[string]any, severity string) {
	if l.cfg.Connection.Address == "" {
		if os.Getenv("GU_REMOTE_LOG_DEBUG") == "true" {
			fmt.Println("No address for remote logging.")
		}
		return
	}
	l.dispatch(l.buildRecord(msg, add, severity))
}

func (l *logger) dispatch(data map[string]any) {
	switch l.cfg.Connection.Protocol {
	case "ndjson":
		l.enqueueNdJson(data)
	case "http":
		l.enqueueJson(data)
	default:
		// tcp and udp sockets keep their own path: one short connection per line.
		go l.sendJson(data)
	}
}

// enqueueNdJson hands the line to the sink. The log time is taken here, not when the batch is sent.
func (l *logger) enqueueNdJson(data map[string]any) {
	if l.sink == nil || !l.checkRemoteSetupSanity() {
		return
	}
	data = sanitizeRecord(data)
	l.sink.enqueue(sinkItem{
		addr:   l.cfg.Connection.Address + "?_stream_fields=stream&_time_field=date&_msg_field=event." + l.cfg.Keys.Message,
		data:   data,
		date:   time.Now().UTC().Format(time.RFC3339Nano),
		stream: l.cfg.Connection.StreamName,
	})
}

// enqueueJson hands one marshaled json document to the sink (one request per document).
func (l *logger) enqueueJson(data map[string]any) {
	if l.sink == nil || !l.checkRemoteSetupSanity() {
		return
	}
	l.sink.enqueue(sinkItem{addr: l.cfg.Connection.Address, payload: marshalRecord(data)})
}

func (l *logger) sendJson(data map[string]any) bool {
	if !l.checkRemoteSetupSanity() {
		return false
	}

	payload := marshalRecord(data)

	if os.Getenv("GU_REMOTE_LOG_DEBUG") == "true" {
		fmt.Println(string(payload))
	}

	return l.sendJsonViaSocket(payload)
}

func (l *logger) sendJsonViaSocket(payload []byte) bool {
	conn := l.connect(l.cfg.Connection)
	if conn == nil {
		if os.Getenv("GU_REMOTE_LOG_DEBUG") == "true" {
			fmt.Println("No connection for remote logging.")
		}
		return false
	}
	defer conn.Close()

	_, err := conn.Write(payload)
	if err != nil {
		print("ERROR", l.cfg.Prefix, "cannot write payload", err.Error())
		return false
	}
	return true
}

func (l *logger) sendString(data string) bool {
	if l.cfg.Connection.Address == "" {
		return false
	}

	if os.Getenv("GU_REMOTE_LOG_DEBUG") == "true" {
		fmt.Println(data)
	}

	conn := l.connect(l.cfg.Connection)
	if conn == nil {
		return false
	}
	defer conn.Close()

	_, err := conn.Write([]byte(data))
	if err != nil {
		print("ERROR", l.cfg.Prefix, "cannot write string", err.Error())
		return false
	}
	return true
}

func getMsg(logs ...any) string {
	msg := fmt.Sprintln(logs...)
	return strings.TrimSuffix(msg, "\n")
}

func (l *logger) printLog(newline bool, level, color string, logs ...any) {
	// add prefix
	if l.cfg.Prefix != "" {
		logs = append([]any{l.cfg.Prefix}, logs...)
	}

	// add level
	if level != "" {
		logs = append([]any{color + level + ":" + config.Reset}, logs...)
	}

	// add timestamp
	if l.cfg.LogTimestamp {
		logs = append([]any{l.getFormattedTimestamp()}, logs...)
	}

	// add newline
	if newline {
		fmt.Println(logs...)
	} else {
		fmt.Print(logs...)
	}
}

func (l *logger) getFormattedTimestamp() string {
	// timestamp
	var ts time.Time
	if l.cfg.IsUtc {
		ts = time.Now().UTC()
	} else {
		ts = time.Now()
	}
	return ts.Format(l.cfg.TimeFormat)
}

func (l *logger) checkRemoteSetupSanity() bool {
	// check address
	if l.cfg.Connection.Address == "" {
		if os.Getenv("GU_REMOTE_LOG_DEBUG") == "true" {
			fmt.Println("No address for remote logging.")
		}
		return false
	}
	return true
}
