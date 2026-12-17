# What

NiceLog supports:

- Command line logging
- Remote logging

Enrich your logs with:

- Severity
- Timestamps
- Any additional maps
    - Add common data -> added to each log
    - Add custom map per log

# Local logging

Setup how your logs should be looking and start logging.

*Example*

```
# info log (INFO prefix)
log.Info("I just want to inform you ...")

# error log (red colored ERROR prefix)
log.Error("Trrrrrrouble!!!")

# success log (green colored INFO prefix)
log.Success("This was a great success!")

# enrich log with data
log.InfoD(map[string]string{"ping":"pong"}, "Ping is pong")
```

# JSON output on stdout

By default stdout is human readable text. `log.SetFormat(log.FormatJSON)` (or `NICELOG_FORMAT=json` in the
environment) writes exactly one JSON line per log call instead, without ANSI codes, so a collector that tails
the container's stdout (Vector, Fluent Bit, Promtail, Victoria Logs agents) receives the structured data.

```
log.SetFormat(log.FormatJSON)   // default log.FormatText
log.SetCommonData(map[string]any{"service": "api"})
log.InfoD(map[string]any{"jobID": id}, "job queued")
// {"jobID":"42","message":"job queued","service":"api","severity":"INFO","timestamp":"2026-12-17T14:05:19.843Z"}
```

- Message, severity and timestamp are under the configured `Keys` (default `message`, `severity`,
  `timestamp`). The data map and the common data are merged at the top level.
- `Print`, `Println` and `LogString` have no severity: the severity key is left out.
- The timestamp is RFC 3339 with nanoseconds in UTC. `SetTimeFormat`, `SetIsUtc` and `SetLogTimestamp` only
  apply to text mode.
- Key precedence (also for the remote sinks, in both formats): the reserved message, severity and timestamp keys
  win. A key of the data map or the common data that clashes with one is kept with a `_` prefix
  (`message` becomes `_message`). Common data overrides the data map of a call for other keys.
- A value JSON cannot encode is replaced, the line is not lost: channels, funcs, NaN, Stringers and errors by their `fmt.Sprint` form, maps, slices, structs and pointers (a cycle is the usual cause) by `<unmarshalable TYPE>`.
- Every line is written with one `Write`, concurrent calls cannot interleave inside a line.
- In JSON mode the remote sinks get the same record, including the UTC nanosecond timestamp.

Collector setup, for Victoria Logs (vlagent or Vector `http` sink to `/insert/jsonline`) point the fields at the keys:

```
_msg_field=message
_time_field=timestamp
```

e.g. `http://victorialogs:9428/insert/jsonline?_msg_field=message&_time_field=timestamp&_stream_fields=service`.
With a collector the in-process sink can stay off: leave `log.Connect` out.

# Remote logging

Currently supports:
- Socket (tcp, udp)
- Http post
- NdJson

Connect the logger and start logging.

```
# connect to tcp socket
log.Connect(log.Connection{
    Address:    "http://localhost:3443",
    Protocol:   "tcp",
})
log.Info("info log")

# connect to ndjson compatible client (e.g. victoria logs)
log.Connect(log.Connection{
    Address:    "http://localhost:9428/insert/jsonline",
    Protocol:   "ndjson",
    StreamName: "test",
})
log.Info("info log")
```

## http and ndjson delivery

The `http` and `ndjson` protocols do not post from the logging call. A log call only puts the line on a
queue and returns, a small fixed set of workers sends from one http client with keep-alive, and `ndjson`
lines are batched into one request. This keeps a service from opening a connection per log line.

```
log.Connect(log.Connection{
    Address:       "http://localhost:9428/insert/jsonline",
    Protocol:      "ndjson",
    StreamName:    "test",
    BatchSize:     100,              // lines per request, default 100
    FlushInterval: time.Second,      // longest a partial batch waits, default 1s
    QueueSize:     10000,            // lines waiting for a worker, default 10000
    HTTPTimeout:   5 * time.Second,  // one request, default 5s
})
defer log.Close()                    // or log.Flush(), before the process exits
```

- The time of a line (`date`) is taken when it is logged, not when its batch is sent.
- A full queue drops the newest line instead of blocking the caller. `log.Dropped()` returns the count and
  a notice goes to stderr at most every 10 seconds.
- A failed request is not retried. A log sink must not back up the service.
- `log.Flush()` waits (at most 5 seconds) until everything accepted so far is sent. Without it, the last
  lines of a process, up to one flush interval, are lost. `log.Close()` flushes and stops the workers.
- The socket protocols (`tcp`, `udp`) are unchanged.
