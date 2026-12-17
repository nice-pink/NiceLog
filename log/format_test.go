package log

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"math"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nice-pink/NiceLog/log/config"
)

// captureStdout runs fn with os.Stdout redirected and returns what was written.
func captureStdout(t *testing.T, fn func()) []byte {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	done := make(chan []byte)
	go func() { b, _ := io.ReadAll(r); done <- b }()
	fn()
	os.Stdout = old
	w.Close()
	return <-done
}

// withFormat sets format, common data and level for a test and restores the shared config after.
func withFormat(t *testing.T, f Format, common map[string]any) {
	t.Helper()
	c := defaultLogger.cfg
	oldF, oldC, oldL, oldK := c.Format, c.CommonData, c.LogLevel, c.Keys
	t.Cleanup(func() { c.Format, c.CommonData, c.LogLevel, c.Keys = oldF, oldC, oldL, oldK })
	c.Format, c.CommonData, c.LogLevel = f, common, config.LLVerbose
}

func lines(t *testing.T, out []byte) []map[string]any {
	t.Helper()
	var res []map[string]any
	for _, l := range bytes.Split(bytes.TrimSuffix(out, []byte("\n")), []byte("\n")) {
		var m map[string]any
		if err := json.Unmarshal(l, &m); err != nil {
			t.Fatalf("not one valid json line: %q: %v", l, err)
		}
		res = append(res, m)
	}
	return res
}

func TestTextFormatUnchanged(t *testing.T) {
	withFormat(t, FormatText, nil)
	out := string(captureStdout(t, func() {
		Info("hello", 1)
		InfoD(map[string]any{"a": 1}, "with data")
		Error("bad")
		Success("ok")
		Print("no newline")
		Println("nl")
		LogString("raw")
	}))
	want := "\x1b[97mINFO:\x1b[0m hello 1\n" +
		"\x1b[97mINFO:\x1b[0m with data\n" +
		"\x1b[31mERROR:\x1b[0m bad\n" +
		"\x1b[32mINFO:\x1b[0m ok\n" +
		"no newline" +
		"nl\n" +
		"\x1b[0mSTRING:\x1b[0m raw\n"
	if out != want {
		t.Fatalf("text output changed:\n got %q\nwant %q", out, want)
	}
}

func TestJSONGoldenPerLevel(t *testing.T) {
	withFormat(t, FormatJSON, nil)
	calls := []struct {
		sev string
		fn  func()
	}{
		{"VERBOSE", func() { VerboseD(map[string]any{"k": "v"}, "m") }},
		{"DEBUG", func() { DebugD(map[string]any{"k": "v"}, "m") }},
		{"INFO", func() { InfoD(map[string]any{"k": "v"}, "m") }},
		{"WARN", func() { WarnD(map[string]any{"k": "v"}, "m") }},
		{"ERROR", func() { ErrorD(map[string]any{"k": "v"}, "m") }},
		{"CRITICAL", func() { CriticalD(map[string]any{"k": "v"}, "m") }},
		{"SUCCESS", func() { SuccessD(map[string]any{"k": "v"}, "m") }},
		{"INFO", func() { Info("m") }},
	}
	for _, c := range calls {
		out := captureStdout(t, c.fn)
		if bytes.Contains(out, []byte("\x1b")) {
			t.Fatalf("ansi code in %q", out)
		}
		m := lines(t, out)[0]
		ts, err := time.Parse(time.RFC3339Nano, m["timestamp"].(string))
		if err != nil || ts.Location() != time.UTC {
			t.Fatalf("timestamp %v: %v", m["timestamp"], err)
		}
		delete(m, "timestamp")
		want := map[string]any{"message": "m", "severity": c.sev}
		if c.sev != "INFO" || m["k"] != nil {
			want["k"] = "v"
		}
		if len(m) != len(want) {
			t.Fatalf("%s: got %v want %v", c.sev, m, want)
		}
		for k, v := range want {
			if m[k] != v {
				t.Fatalf("%s: got %v want %v", c.sev, m, want)
			}
		}
	}
}

func TestJSONCommonDataAndNoSeverity(t *testing.T) {
	withFormat(t, FormatJSON, map[string]any{"svc": "api"})
	for _, fn := range []func(){func() { Print("a", "b") }, func() { Println("a", "b") }, func() { LogString("a", "b") }} {
		m := lines(t, captureStdout(t, fn))[0]
		if m["svc"] != "api" || m["message"] != "a b" {
			t.Fatalf("got %v", m)
		}
		if _, ok := m["severity"]; ok {
			t.Fatalf("severity set without a level: %v", m)
		}
	}
}

func TestJSONUnmarshalableValue(t *testing.T) {
	withFormat(t, FormatJSON, nil)
	m := lines(t, captureStdout(t, func() {
		InfoD(map[string]any{"ch": make(chan int), "nan": math.NaN(), "ok": 1}, "m")
	}))[0]
	if m["message"] != "m" || m["ok"] != float64(1) || !strings.HasPrefix(m["ch"].(string), "0x") || m["nan"] != "NaN" {
		t.Fatalf("got %v", m)
	}
}

// Reserved keys win over data and common data; a clashing key is kept with a "_" prefix.
func TestJSONKeyPrecedence(t *testing.T) {
	withFormat(t, FormatJSON, map[string]any{"severity": "common"})
	m := lines(t, captureStdout(t, func() {
		InfoD(map[string]any{"message": "x", "timestamp": "y", "severity": "z", "_message": "kept"}, "real")
	}))[0]
	if m["message"] != "real" || m["severity"] != "INFO" || m["timestamp"] == "y" {
		t.Fatalf("reserved key overwritten: %v", m)
	}
	if m["_message"] != "kept" || m["__message"] != "x" {
		t.Fatalf("clashing key lost or collided: %v", m)
	}
	if m["_timestamp"] != "y" || m["_severity"] == nil {
		t.Fatalf("clashing key lost: %v", m)
	}
}

func TestJSONCustomKeys(t *testing.T) {
	withFormat(t, FormatJSON, nil)
	defaultLogger.cfg.Keys = config.Keys{Timestamp: "_time", Message: "_msg", Severity: "level"}
	m := lines(t, captureStdout(t, func() { Warn("m") }))[0]
	if m["_msg"] != "m" || m["level"] != "WARN" || m["_time"] == nil {
		t.Fatalf("got %v", m)
	}
}

func TestJSONConcurrentLinesIntact(t *testing.T) {
	withFormat(t, FormatJSON, nil)
	const n, per = 20, 50
	big := strings.Repeat("x", 5000)
	out := captureStdout(t, func() {
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				for j := 0; j < per; j++ {
					InfoD(map[string]any{"g": i, "pad": big}, "m")
				}
			}(i)
		}
		wg.Wait()
	})
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(nil, 1<<20)
	count := 0
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil || m["pad"] != big {
			t.Fatalf("damaged line: %v", err)
		}
		count++
	}
	if count != n*per {
		t.Fatalf("got %d lines, want %d", count, n*per)
	}
}

func TestEnvSelectsJSON(t *testing.T) {
	t.Setenv("NICELOG_FORMAT", "JSON")
	c := defaultLogger.cfg
	old := c.Format
	t.Cleanup(func() { c.Format = old })
	if l := newLogger(); l.cfg.Format != FormatJSON {
		t.Fatal("NICELOG_FORMAT=json ignored")
	}
}

func TestJSONNilKeyCollision(t *testing.T) {
	withFormat(t, FormatJSON, nil)
	m := lines(t, captureStdout(t, func() { InfoD(map[string]any{"_message": nil, "message": "x"}, "real") }))[0]
	if m["__message"] != "x" || m["message"] != "real" {
		t.Fatalf("got %v", m)
	}
}

func TestRemoteRecordRepairsUnmarshalable(t *testing.T) {
	rec := map[string]any{"ch": make(chan int), "ok": 1}
	var m map[string]any
	if err := json.Unmarshal(marshalRecord(rec), &m); err != nil || m["ok"] != float64(1) {
		t.Fatalf("got %v %v", m, err)
	}
	if _, err := json.Marshal(sanitizeRecord(rec)); err != nil {
		t.Fatal(err)
	}
}

func TestJSONCommonDataCollisionKeepsPayload(t *testing.T) {
	withFormat(t, FormatJSON, map[string]any{"_message": "common", "severity": "ERROR"})
	m := lines(t, captureStdout(t, func() { InfoD(map[string]any{"message": "payload"}, "real") }))[0]
	if m["message"] != "real" || m["_message"] != "common" || m["__message"] != "payload" || m["severity"] != "INFO" || m["_severity"] != "ERROR" {
		t.Fatalf("got %v", m)
	}
}

func TestJSONNoSeverityCallIgnoresCommonSeverity(t *testing.T) {
	withFormat(t, FormatJSON, map[string]any{"severity": "ERROR"})
	m := lines(t, captureStdout(t, func() { Println("hello") }))[0]
	if _, ok := m["severity"]; ok || m["_severity"] != "ERROR" {
		t.Fatalf("got %v", m)
	}
}

func TestJSONLogStringReachesHTTPSink(t *testing.T) {
	rec := &recorder{}
	srv := rec.serve(t)
	defer srv.Close()
	withFormat(t, FormatJSON, nil)
	c := defaultLogger.cfg
	oldConn := c.Connection
	defer func() { c.Connection = oldConn }()
	Connect(Connection{Address: srv.URL, Protocol: "http"})
	captureStdout(t, func() { LogString("hello") })
	if !Flush() {
		t.Fatal("flush")
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.requests != 1 {
		t.Fatalf("requests %d", rec.requests)
	}
	Close()
}

func TestJSONCyclicValueDoesNotCrash(t *testing.T) {
	withFormat(t, FormatJSON, nil)
	m := map[string]any{}
	m["self"] = m
	type node struct{ Next *node }
	n := &node{}
	n.Next = n
	out := lines(t, captureStdout(t, func() { InfoD(map[string]any{"payload": m, "n": n, "s": []any{m}}, "failed") }))[0]
	if out["message"] != "failed" || out["payload"] != "<unmarshalable map[string]interface {}>" {
		t.Fatalf("got %v", out)
	}
}
