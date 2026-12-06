# uptime-checker

Check HTTP endpoints from a text file. Run a single batch for a terminal report, or use the local dashboard to watch for failures and recoveries. Both modes use the same Go HTTP client and worker pool.

## Build

Install Go 1.27.3 or later. From the project folder in PowerShell, build the executable used in the examples below.

```powershell
go build -o uptime-checker.exe .
```

## Run once

The included example, `urls.txt`, checks `https://example.com/` and requires internet access.

```powershell
.\uptime-checker.exe -file .\urls.txt -workers 5 -timeout 2s
$LASTEXITCODE
```

The report prints one row per attempted request in input order, then summarizes the whole batch. The summary's elapsed time includes time spent waiting for a worker. Press Ctrl+C to cancel active requests. Completed checks keep their outcomes, and entries that never started count as skipped. Reports go to stdout and diagnostics to stderr.

## URL lists and flags

Pass your own list with `-file PATH`. Put one absolute HTTP or HTTPS URL with a hostname on each line.

```text
# Local development server
http://127.0.0.1:8080/ready
http://127.0.0.1:8080/health
```

Explicit ports must be between 1 and 65535. Leave credentials and fragments out of the URLs. Blank lines, surrounding whitespace, and full-line comments starting with `#` are ignored. Duplicate URLs receive separate checks. Requests start only after the list passes validation. Invalid entries produce a diagnostic with the filename and line number.

Save the list as UTF-8, with or without a byte-order mark, or as UTF-16 or UTF-32 with a byte-order mark. Windows PowerShell 5.1 writes UTF-16 with `>` and `Out-File`, UTF-32 with `-Encoding UTF32`, and UTF-8 with a byte-order mark with `Set-Content -Encoding UTF8`. Its `>>` and `Out-File -Append`, and `cmd`'s `echo >>`, add text in their own encoding whatever the list's encoding: `>>` appends UTF-16 without a byte-order mark to any list that is not already little-endian UTF-16, the encoding `>` writes. The checker rejects a list that mixes encodings and names the line where the other encoding starts. To add a URL to any list, use `Add-Content -Encoding UTF8 urls.txt '', 'https://new.example/'`. It writes in the list's encoding, and the empty first value ends the last line if the list has no final line break; the blank line it leaves otherwise is ignored. Text added after a last line with no line break joins that line, and the checker cannot always tell: `https://a.example/https://b.example/` is a valid URL.

| Flag | Default | Behavior |
| --- | --- | --- |
| `-file` | Required | Path to the URL list. |
| `-workers` | `5` | Maximum concurrent requests, capped at the number of entries. Use `1` to check sequentially. |
| `-timeout` | `5s` | Time limit for each started request. |
| `-dashboard` | Off | Monitor continuously and serve the dashboard at `http://127.0.0.1:9090/`. |
| `-interval` | `1m` | Delay between the completion of one dashboard batch and the start of the next. |
| `-h` | — | Print usage and exit. |

Workers, timeout, and interval must be positive. Include a unit in durations, such as `500ms` or `2s`.

## Run the dashboard offline

The dashboard assets are embedded in the Go executable. For this demo, use Python 3 to serve the sample endpoints. In one PowerShell window, run this command from the project folder.

```powershell
python -m http.server 8080 --bind 127.0.0.1
```

In a second PowerShell window, run the built checker from the project folder. Copying the sample list into a new temporary directory gives each demo its own history file.

```powershell
$demoDir = Join-Path ([System.IO.Path]::GetTempPath()) ("uptime-checker-" + [guid]::NewGuid())
New-Item -ItemType Directory -Path $demoDir | Out-Null
$demoList = Join-Path $demoDir "local-urls.txt"
Copy-Item -LiteralPath .\local-urls.txt -Destination $demoList
.\uptime-checker.exe -dashboard -file $demoList -interval 5s
```

Open the dashboard and wait for the first batch. The two sample entries in `local-urls.txt` should show these results.

| Monitored URL | Expected result | Reason |
| --- | --- | --- |
| `http://127.0.0.1:8080/` | **UP / 200** | Python serves the project directory. |
| `http://127.0.0.1:8080/missing-page` | **DOWN / 404** | The server responds, but the requested page is missing. |

To see an outage and recovery, press Ctrl+C in the **Python server** window. Wait until both entries show **ERROR**, then rerun the Python command. Under **Recent status changes**, the root returns to **UP** and the missing page returns to **DOWN**. Select the bars in **Recent checks** to see individual timestamps, status codes, timings, and errors.

To stop monitoring, press Ctrl+C in the **checker** window. You can close the browser and leave the checker running. To resume the demo with its saved history, rerun the final checker command in the same PowerShell window with the same `$demoList`.

### Batch timing and history

The first batch starts immediately. The dashboard shows when a batch is in progress and when the most recent batch completed. It displays each batch's results together after all checks finish and the checker attempts to save history. The browser polls for updates every two seconds. A failure therefore appears only after the slowest check in its batch finishes, which is at least one `-timeout` when any entry times out. Lower `-timeout` to shorten that wait. See [Benchmark](#benchmark) for measurements.

The checker retains up to 60 completed checks per URL list entry in `<input-file>.history.json` beside the input file. It matches saved history by URL and, for duplicates, by occurrence. Restart the checker after editing the list. If a history write fails, the dashboard shows the error and the checker retries the save after the next completed batch.

If the history file is empty, is not valid JSON, or has an unsupported version or layout, the checker renames it to `<input-file>.damaged-<number>.history.json` in the same folder and starts without saved history. It prints a warning with both paths, and the dashboard shows the new path. Later saves never overwrite the renamed file. If the rename fails, the dashboard exits with code 2 and leaves the file in place.

When the checker resumes with saved history, those samples appear immediately in **Recent checks** and **Check success rate**. Endpoint status stays **PENDING** until the first batch of the new run finishes. **Endpoints up** and **Average response** also wait for that batch. An interrupted batch contributes no history samples.

| Dashboard metric | Meaning |
| --- | --- |
| **Endpoints up** | Entries that returned 2xx in the latest completed batch, out of all entries in the list. |
| **Check success rate** | Percentage of retained checks that returned 2xx, including restored checks. |
| **Average response** | Mean time to response headers across entries whose latest check received an HTTP status, including non-2xx responses. |

## Check outcomes

| Outcome | Meaning |
| --- | --- |
| UP | The endpoint returned a 2xx status. |
| DOWN | The endpoint returned another status, including redirects. |
| TIMEOUT | The request hit a client or network timeout before receiving response headers. |
| ERROR | The request failed, for example during connection setup or TLS verification. |
| CANCELED | A started request returned an error after the run was interrupted. |

Each check sends an HTTP GET, uses the original URL's response, and keeps TLS verification enabled. The reported time runs from immediately before `Client.Do` until response headers arrive or the request fails. The checker closes the response body without reading it, which can limit HTTP/1.x connection reuse.

## Exit codes

| Exit code | Meaning |
| --- | --- |
| 0 | Help was requested, or every check in a one-shot run returned UP. |
| 1 | A one-shot run returned at least one DOWN, TIMEOUT, or ERROR. |
| 2 | Invalid flags or input, or a dashboard startup or server error. |
| 130 | The checker was interrupted in either mode. |

## Verify locally

```powershell
go test ./...
go vet ./...
go test -run '^$' -bench '^BenchmarkCheckBatch$' -benchtime=1x -count=3
go test -run '^$' -bench '^BenchmarkDashboardStatus$' -count=3
go test -run '^$' -bench '^BenchmarkFailureVisibility$' -benchtime=1x -count=3
```

The tests and benchmarks run offline; the ones that send requests use loopback servers. On Windows the race detector needs cgo and a C compiler. MSYS2's UCRT64 GCC works: put its bin directory on the path and enable cgo first.

```powershell
$env:Path = "C:\msys64\ucrt64\bin;$env:Path"
$env:CGO_ENABLED = "1"
go test -race ./...
```

### Benchmark

Each measurement times one call to `checkBatch` with 20 entries pointing to the same local server. The handler waits 100 ms before sending a 204, and each request has a 10s timeout. Worker startup, the requests, and result collection are included. File parsing, server setup, and output formatting are excluded.

| Workers | Run 1 | Run 2 | Run 3 |
| ---: | ---: | ---: | ---: |
| 1 | 2015.805 ms | 2013.235 ms | 2011.677 ms |
| 5 | 403.365 ms | 403.064 ms | 403.181 ms |

Measured with Go 1.27.3 on Windows/amd64, Intel Core i5-12400F. One worker waits through twenty header delays. Five workers can overlap those waits in four groups.

`BenchmarkDashboardStatus` times one `GET /api/status` for a snapshot in which every entry holds 60 checks. **Unchanged** sends the `ETag` from the previous response and receives 304 Not Modified with no body. **Batch start** follows a snapshot that changes only the batch start time. The request names the endpoint data the page already holds, so the 195-byte response leaves that data out. **New results** encodes, tags, and sends the full body, which happens once for each completed batch. Times are the mean of three runs.

| Entries | Unchanged | Batch start | New results | Full body size |
| ---: | ---: | ---: | ---: | ---: |
| 10 | 3.8 µs | 5.5 µs | 0.25 ms | 61,725 bytes |
| 100 | 6.5 µs | 8.6 µs | 2.9 ms | 615,887 bytes |
| 1,000 | 4.1 µs | 5.6 µs | 23.4 ms | 6,211,908 bytes |

In a headless Chrome run with 200 entries holding 60 checks each, every batch start transferred 377 bytes and every completed batch about 1.08 MB.

`BenchmarkFailureVisibility` runs one dashboard batch of 20 entries with 5 workers and the default 5s timeout. The first entry returns 503 immediately. Then come the entries that time out, fast 204 responses, and a final 503. Each value is the time from receiving the first 503 to publishing the batch.

| Timeouts in the batch | Run 1 | Run 2 | Run 3 |
| ---: | ---: | ---: | ---: |
| 0 | 3.2 ms | 1.7 ms | 2.1 ms |
| 1 | 5,001 ms | 5,001 ms | 5,002 ms |
| 6 | 10,002 ms | 10,001 ms | 10,000 ms |

With more timeouts than workers, the remaining timeouts wait for a free worker and add another timeout. The browser then shows the batch at its next poll. In a headless Chrome run with a 2s timeout, batches appeared 0.3 to 1.4 s after publication (mean 0.8 s over 7 batches).

## Implementation

- The worker pool in `batch.go` limits concurrency, drains the results channel until all workers exit, and restores input order using each result's index.
- `signal.NotifyContext` in `main.go` passes interruption through to the producer, workers, and HTTP requests. The cancellation test in `cli_test.go` checks the partial report and exit code after interrupting an active request.
- The monitor in `dashboard.go` publishes immutable snapshots through an atomic pointer. The browser reads them from `GET /api/status`. The handler encodes each snapshot once and tags it with an `ETag`. The browser sends the tag back, so polls between batches receive 304 Not Modified without a body. Each response also names its endpoint data in `endpointsTag`. The browser sends that name back as a query parameter. When the endpoint data still matches, as it does when a batch starts, the response leaves it out and the browser keeps its copy. `history.go` writes history to a temporary file and renames it into place after a successful write and sync.
