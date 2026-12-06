# uptime-checker

Check HTTP endpoints from a text file. Run a single batch for a terminal report, or use the local dashboard to watch for failures and recoveries. Both modes use the same Go HTTP client and worker pool.

## Build

Install Go 1.27.3 or later. From the project folder in PowerShell, build the executable used in the examples below.

```powershell
go build -o uptime-checker.exe .
```

## Run once

The included example checks `https://example.com/` and requires internet access. [urls.txt](urls.txt)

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

Open the dashboard and wait for the first batch. The two sample entries should show these results. [Dashboard](http://127.0.0.1:9090/) · [local-urls.txt](local-urls.txt)

| Monitored URL | Expected result | Reason |
| --- | --- | --- |
| `http://127.0.0.1:8080/` | **UP / 200** | Python serves the project directory. |
| `http://127.0.0.1:8080/missing-page` | **DOWN / 404** | The server responds, but the requested page is missing. |

To see an outage and recovery, press Ctrl+C in the **Python server** window. Wait until both entries show **ERROR**, then rerun the Python command. Under **Recent status changes**, the root returns to **UP** and the missing page returns to **DOWN**. Select the bars in **Recent checks** to see individual timestamps, status codes, timings, and errors.

To stop monitoring, press Ctrl+C in the **checker** window. You can close the browser and leave the checker running. To resume the demo with its saved history, rerun the final checker command in the same PowerShell window with the same `$demoList`.

### Batch timing and history

The first batch starts immediately. The dashboard shows when a batch is in progress and when the most recent batch completed. It displays each batch's results together after all checks finish and the checker attempts to save history. The browser polls for updates every two seconds.

The checker retains up to 60 completed checks per URL list entry in `<input-file>.history.json` beside the input file. It matches saved history by URL and, for duplicates, by occurrence. Restart the checker after editing the list. If a history write fails, the dashboard shows the error and the checker retries the save after the next completed batch.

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
```

The tests and benchmark use loopback servers and run offline. The Windows race build used MSYS2 UCRT64 GCC. To reproduce that setup, put its bin directory on the current shell's path and enable cgo before the race command.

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

## Implementation

- The worker pool limits concurrency, drains the results channel until all workers exit, and restores input order using each result's index. [Worker pool](batch.go)
- `signal.NotifyContext` passes interruption through to the producer, workers, and HTTP requests. The CLI cancellation test checks the partial report and exit code after interrupting an active request. [CLI](main.go) · [Cancellation test](cli_test.go)
- The monitor publishes immutable snapshots through an atomic pointer. The browser reads them from `GET /api/status`. History is written to a temporary file and renamed into place after a successful write and sync. [Dashboard](dashboard.go) · [History](history.go)

## Known gaps

- [ ] **Measure how long failures take to appear.** An endpoint can return a 503 immediately while the dashboard still shows its previous UP result. Publication waits for the remaining checks and the history save attempt, then the browser picks up the result on its next poll. Use a mix of fast successes, immediate failures, and timeouts to measure the delay from receiving a 503 to displaying it. Use that measurement to decide whether to publish individual results sooner. [Monitor](dashboard.go) · [Browser polling](web/dashboard.js)
- [ ] **Resume monitoring when saved history is damaged.** Malformed JSON or an unsupported history version causes dashboard startup to exit before the first probe. Add a recovery path that preserves the original file, shows a warning, and allows fresh checks to run. Test that a later save leaves the original file available for recovery. [History loader](history.go) · [Dashboard startup](dashboard.go)
- [ ] **Benchmark dashboard polling at realistic list sizes.** The existing benchmark measures worker concurrency against one fixed-delay endpoint. Each status poll also encodes and transfers the full retained history, even between batches. At 1,000 entries with 60 samples each, that is 60,000 observations per poll per browser. Measure response size and encoding cost for an unchanged snapshot before choosing an optimization. [Benchmark](batch_test.go) · [Status API](dashboard.go)
- [ ] **Accept UTF-8 URL lists with a byte-order mark.** A valid URL on the first line of such a file currently fails validation. Handle the leading mark before parsing line one and add a regression test using a BOM-prefixed URL list. [Input parser](input.go) · [CLI tests](cli_test.go)
- [ ] **Test the dashboard startup and shutdown path.** Existing tests exercise the monitor and handler directly. Add a test through `runDashboard` that starts the listener, fetches status, cancels the run, and verifies that the listener closes and the function returns exit code 130. Cover the startup error when the port is already in use. [Dashboard lifecycle](dashboard.go) · [Dashboard tests](dashboard_test.go)
- [ ] **Clean up the source distribution.** The project folder includes a built Windows executable and a generated `local-urls.txt.history.json`. Check the source distribution for both artifacts and keep future build outputs and runtime history out of it. Keep the sample URL lists for the offline demo.
