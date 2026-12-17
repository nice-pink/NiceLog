package log

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nice-pink/NiceLog/log/config"
)

// recorder is a fake log sink: it counts requests and connections and keeps every ndjson line.
type recorder struct {
	mu       sync.Mutex
	requests int
	lines    []map[string]any
	rawTimes []time.Time
	conns    atomic.Int32
	block    chan struct{} // when non-nil, handlers wait for it to be closed
	delay    time.Duration // how long a handler works before it answers
}

func (r *recorder) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if r.block != nil {
			<-r.block
		}
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.requests++
		sc := bufio.NewScanner(bytes.NewReader(body))
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var doc map[string]any
			if err := json.Unmarshal(sc.Bytes(), &doc); err != nil {
				doc = map[string]any{"unparsed": sc.Text()}
			}
			r.lines = append(r.lines, doc)
			r.rawTimes = append(r.rawTimes, time.Now())
		}
		r.mu.Unlock()
		if r.delay > 0 {
			time.Sleep(r.delay)
		}
		_, _ = w.Write([]byte("ok"))
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			r.conns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

func (r *recorder) count() (requests, lines int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.requests, len(r.lines)
}

// freshLogger swaps in a clean global logger and closes its connection when the test ends.
func freshLogger(t *testing.T) {
	t.Helper()
	// The logger prints every line to stdout; keep the test output readable, and restore it for the
	// framework's own report.
	if null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0); err == nil {
		old := os.Stdout
		os.Stdout = null
		t.Cleanup(func() { os.Stdout = old; null.Close() })
	}
	c := *config.DefaultConfig()
	c.Connection = config.ConnectionConfig{}
	defaultLogger = &logger{cfg: &c}
	t.Cleanup(func() { Close() })
}

func TestNdJsonBatchesLines(t *testing.T) {
	freshLogger(t)
	rec := &recorder{}
	srv := rec.serve(t)
	Connect(Connection{Address: srv.URL, Protocol: "ndjson", StreamName: "svc", BatchSize: 50, FlushInterval: 20 * time.Millisecond})

	const goroutines, perGoroutine = 20, 25
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				Info(fmt.Sprintf("line-%d-%d", g, i))
			}
		}()
	}
	wg.Wait()
	if !Flush() {
		t.Fatal("Flush did not drain the queue")
	}

	requests, lines := rec.count()
	if lines != goroutines*perGoroutine {
		t.Fatalf("server received %d lines, want %d", lines, goroutines*perGoroutine)
	}
	if requests*5 > lines {
		t.Errorf("%d requests for %d lines: lines were not batched", requests, lines)
	}
	seen := map[string]bool{}
	for _, doc := range rec.lines {
		ev, _ := doc["event"].(map[string]any)
		msg, _ := ev["message"].(string)
		if !strings.HasPrefix(msg, "line-") || seen[msg] {
			t.Fatalf("missing or duplicate message in %v", doc)
		}
		seen[msg] = true
		if doc["stream"] != "svc" {
			t.Errorf("stream = %v, want svc", doc["stream"])
		}
		if _, err := time.Parse(time.RFC3339Nano, fmt.Sprint(doc["date"])); err != nil {
			t.Errorf("date %v is not RFC3339Nano: %v", doc["date"], err)
		}
	}
	if Dropped() != 0 {
		t.Errorf("Dropped = %d, want 0", Dropped())
	}
}

func TestHttpProtocolReusesConnections(t *testing.T) {
	freshLogger(t)
	// A server that takes a few ms keeps all 4 workers busy at once.
	rec := &recorder{delay: 5 * time.Millisecond}
	srv := rec.serve(t)
	Connect(Connection{Address: srv.URL, Protocol: "http"})

	const lines = 300
	for i := 0; i < lines; i++ {
		Info(fmt.Sprintf("doc-%d", i))
	}
	if !Flush() {
		t.Fatal("Flush did not drain the queue")
	}
	requests, _ := rec.count()
	if requests != lines {
		t.Errorf("requests = %d, want one per document (%d)", requests, lines)
	}
	// Before the sink every line was posted from its own goroutine, and under load nearly every post dialed
	// a connection. The sink has 4 workers and keeps connections alive, so a handful is all it needs.
	if n := rec.conns.Load(); n > 8 {
		t.Errorf("%d connections for %d requests, want connections to be reused (at most 8)", n, lines)
	}
}

func TestFullQueueDropsInsteadOfBlocking(t *testing.T) {
	freshLogger(t)
	rec := &recorder{block: make(chan struct{})}
	srv := rec.serve(t)
	Connect(Connection{Address: srv.URL, Protocol: "ndjson", StreamName: "svc", BatchSize: 1, QueueSize: 5, FlushInterval: time.Hour})

	goroutinesBefore := runtime.NumGoroutine()
	const lines = 200
	start := time.Now()
	for i := 0; i < lines; i++ {
		Info(fmt.Sprintf("line-%d", i))
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("logging %d lines against a stuck sink took %s: callers must never block", lines, d)
	}
	if grew := runtime.NumGoroutine() - goroutinesBefore; grew > 20 {
		t.Errorf("goroutines grew by %d: the number of goroutines must not follow the number of lines", grew)
	}
	dropped := Dropped()
	if dropped == 0 {
		t.Fatal("a full queue dropped nothing")
	}

	close(rec.block)
	if !Flush() {
		t.Fatal("Flush did not drain the queue after the sink recovered")
	}
	if _, got := rec.count(); got != lines-int(dropped) {
		t.Errorf("server received %d lines, want accepted = %d - dropped %d = %d", got, lines, dropped, lines-int(dropped))
	}
}

func TestCloseFlushesPartialBatch(t *testing.T) {
	freshLogger(t)
	rec := &recorder{}
	srv := rec.serve(t)
	Connect(Connection{Address: srv.URL, Protocol: "ndjson", StreamName: "svc", BatchSize: 1000, FlushInterval: time.Hour})

	Info("one")
	Warn("two")
	Error("three")
	if !Close() {
		t.Fatal("Close did not drain the queue")
	}
	if _, lines := rec.count(); lines != 3 {
		t.Errorf("server received %d lines after Close, want 3", lines)
	}
	// After Close a line is dropped, not sent and not blocking.
	Info("late")
	if _, lines := rec.count(); lines != 3 {
		t.Errorf("a line logged after Close reached the server")
	}
}

func TestDateIsTakenWhenLogged(t *testing.T) {
	freshLogger(t)
	rec := &recorder{}
	srv := rec.serve(t)
	Connect(Connection{Address: srv.URL, Protocol: "ndjson", StreamName: "svc", BatchSize: 1000, FlushInterval: 300 * time.Millisecond})

	before := time.Now().UTC()
	Info("timed")
	after := time.Now().UTC()

	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, lines := rec.count(); lines == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the line never arrived")
		}
		time.Sleep(10 * time.Millisecond)
	}
	rec.mu.Lock()
	doc, received := rec.lines[0], rec.rawTimes[0]
	rec.mu.Unlock()
	date, err := time.Parse(time.RFC3339Nano, fmt.Sprint(doc["date"]))
	if err != nil {
		t.Fatal(err)
	}
	if date.Before(before) || date.After(after) {
		t.Errorf("date %s is outside the window the line was logged in [%s, %s]", date, before, after)
	}
	if received.Sub(after) < 150*time.Millisecond {
		t.Skipf("the batch was sent after %s, too early to tell logged time from sent time", received.Sub(after))
	}
}

func TestFlushWithoutConnection(t *testing.T) {
	freshLogger(t)
	if !Flush() || !Close() {
		t.Error("Flush and Close without a connection must report success")
	}
	if Dropped() != 0 {
		t.Errorf("Dropped = %d without a connection, want 0", Dropped())
	}
}
