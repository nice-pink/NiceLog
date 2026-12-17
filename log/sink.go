package log

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Remote http sink.
//
// Every log call used to start its own goroutine that posted one line through an http.Client with the
// default Transport. That Transport keeps 2 idle connections per host, so under load almost every line
// dialed a new connection (and resolved the host again), the number of goroutines was unbounded, and
// the response body was closed without being read. A busy service spent a large share of its CPU in
// connect syscalls (measured in a load test of a service logging a few hundred lines a second: about 27% of
// the CPU in dials and 9% in DNS).
//
// The sink replaces that: log calls only enqueue (never block), a small fixed set of workers posts
// through one client with a tuned Transport, ndjson lines are batched into one request, and a full
// queue drops the newest line and counts it. Flush and Close make a shutdown lose nothing that was
// accepted.

const (
	defaultBatchSize     = 100
	defaultFlushInterval = time.Second
	defaultQueueSize     = 10000
	defaultHTTPTimeout   = 5 * time.Second
	defaultHTTPWorkers   = 4
	// maxBatchBytes caps one request body, whatever the batch size.
	maxBatchBytes = 512 * 1024
	// maxDrainBytes bounds how much of a response body is read to let the connection be reused.
	maxDrainBytes = 64 * 1024
	// dropReportEvery spaces out the stderr notice about dropped lines.
	dropReportEvery = 10 * time.Second
)

// sinkOptions are the tunables of a sink; a zero value takes the default.
type sinkOptions struct {
	// Batch joins ndjson lines into one request. Off for the plain json protocol, which posts one
	// document per request.
	Batch         bool
	BatchSize     int
	FlushInterval time.Duration
	QueueSize     int
	HTTPTimeout   time.Duration
	ContentType   string
}

// sinkItem is one queued log line. payload is set for the plain json protocol (already marshaled),
// data and date for ndjson (marshaled by the worker, so the logging goroutine does no encoding).
type sinkItem struct {
	addr    string
	payload []byte
	data    map[string]any
	date    string
	stream  string
}

type sink struct {
	opts   sinkOptions
	client *http.Client
	queue  chan sinkItem
	kick   chan struct{}
	wg     sync.WaitGroup

	// mu guards closed against a concurrent enqueue sending on a closed channel.
	mu     sync.RWMutex
	closed bool

	pending atomic.Int64
	dropped atomic.Uint64
	failed  atomic.Uint64

	lastDropReport atomic.Int64
	reportedDrops  atomic.Uint64
}

func newSink(opts sinkOptions) *sink {
	if opts.BatchSize <= 0 {
		opts.BatchSize = defaultBatchSize
	}
	if opts.FlushInterval <= 0 {
		opts.FlushInterval = defaultFlushInterval
	}
	if opts.QueueSize <= 0 {
		opts.QueueSize = defaultQueueSize
	}
	if opts.HTTPTimeout <= 0 {
		opts.HTTPTimeout = defaultHTTPTimeout
	}
	workers := defaultHTTPWorkers
	if opts.Batch {
		// One worker owns the partial batch, so a flush has a single owner.
		workers = 1
	}

	s := &sink{
		opts:  opts,
		queue: make(chan sinkItem, opts.QueueSize),
		kick:  make(chan struct{}, workers),
		client: &http.Client{
			Timeout: opts.HTTPTimeout,
			Transport: &http.Transport{
				Proxy: http.ProxyFromEnvironment,
				DialContext: (&net.Dialer{
					Timeout:   3 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				// The default of 2 idle connections per host is what made every line dial.
				MaxIdleConns:        32,
				MaxIdleConnsPerHost: 32,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
	for i := 0; i < workers; i++ {
		s.wg.Add(1)
		go s.run()
	}
	return s
}

// enqueue hands a line to the workers without ever blocking the caller. A full queue (or a closed
// sink) drops the line and counts it.
func (s *sink) enqueue(it sinkItem) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		s.dropped.Add(1)
		return
	}
	s.pending.Add(1)
	select {
	case s.queue <- it:
	default:
		s.pending.Add(-1)
		s.dropped.Add(1)
	}
}

// flush waits until everything enqueued before the call is posted, or the timeout passes. It reports
// whether the queue drained.
func (s *sink) flush(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if s.pending.Load() <= 0 {
			return true
		}
		// Ask the workers to post their partial batch now instead of waiting for the next tick.
		select {
		case s.kick <- struct{}{}:
		default:
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// close flushes, then stops the workers. Lines logged after close are dropped.
func (s *sink) close(timeout time.Duration) bool {
	drained := s.flush(timeout)
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.queue)
	}
	s.mu.Unlock()
	s.wg.Wait()
	s.client.CloseIdleConnections()
	return drained
}

func (s *sink) run() {
	defer s.wg.Done()
	ticker := time.NewTicker(s.opts.FlushInterval)
	defer ticker.Stop()

	var (
		body bytes.Buffer
		n    int
		addr string
	)
	post := func() {
		if n == 0 {
			return
		}
		s.post(addr, body.Bytes(), n)
		body.Reset()
		n = 0
	}

	for {
		select {
		case it, ok := <-s.queue:
			if !ok {
				post()
				return
			}
			if !s.opts.Batch {
				s.post(it.addr, it.payload, 1)
				continue
			}
			if n > 0 && it.addr != addr {
				post()
			}
			addr = it.addr
			if !appendNdJson(&body, it) {
				// Unmarshalable data: nothing to send, but the line was accounted for.
				s.pending.Add(-1)
				s.failed.Add(1)
				continue
			}
			n++
			if n >= s.opts.BatchSize || body.Len() >= maxBatchBytes {
				post()
			}
		case <-ticker.C:
			post()
		case <-s.kick:
			post()
		}
		s.reportDrops()
	}
}

// appendNdJson appends the line as one ndjson document: the log data under "event", the time the line
// was logged under "date" (taken when it was enqueued, not when the batch is sent) and the stream name.
func appendNdJson(body *bytes.Buffer, it sinkItem) bool {
	line, err := json.Marshal(it.data)
	if err != nil {
		return false
	}
	body.WriteString(`{"date":`)
	date, _ := json.Marshal(it.date)
	body.Write(date)
	body.WriteString(`,"event":`)
	body.Write(line)
	stream, _ := json.Marshal(it.stream)
	body.WriteString(`,"stream":`)
	body.Write(stream)
	body.WriteString("}\n")
	return true
}

// post sends one request body and always releases the lines it carried, whatever the outcome (a
// failed send is counted, not retried: a log sink must not back up the service).
func (s *sink) post(addr string, body []byte, lines int) {
	defer s.pending.Add(-int64(lines))

	req, err := http.NewRequest(http.MethodPost, addr, bytes.NewReader(body))
	if err != nil {
		s.failed.Add(uint64(lines))
		return
	}
	if s.opts.ContentType != "" {
		req.Header.Set("Content-Type", s.opts.ContentType)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		s.failed.Add(uint64(lines))
		return
	}
	// Read the (normally empty) body so the connection goes back to the idle pool.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		s.failed.Add(uint64(lines))
	}
}

// reportDrops tells stderr, at most once per dropReportEvery, how many lines were dropped since the
// last notice. It does not go through the logger, which would feed the sink it is reporting on.
func (s *sink) reportDrops() {
	now := time.Now().UnixNano()
	last := s.lastDropReport.Load()
	if now-last < int64(dropReportEvery) || !s.lastDropReport.CompareAndSwap(last, now) {
		return
	}
	total := s.dropped.Load()
	if prev := s.reportedDrops.Swap(total); total > prev {
		fmt.Fprintf(os.Stderr, "NiceLog: dropped %d remote log lines (queue full or closed), %d in total\n", total-prev, total)
	}
}
