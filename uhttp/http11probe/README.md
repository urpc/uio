# Http11Probe tests

This directory contains the reproducible [Http11Probe](https://github.com/http-arena/Http11Probe)
conformance setup used to validate `uhttp` against RFC 9110 and RFC 9112
(compliance, request smuggling, malformed input, header normalization, caching,
cookies, and WebSocket upgrade rejection). Generated reports are intentionally
kept outside the repository.

## Latest result

The full 222-test suite was run against pinned `http-arena/Http11Probe` commit
`d91311da62c48bf8985818545abc29069a882eb4`, once on the native backend and once
on the `stdio` backend, with identical verdicts on both:

- 222 total cases on each backend (170 scored, 52 unscored informational)
- **170 / 170 scored passed (0 `FAIL`, 0 `ERR`)**
- 21 `WARN` (cases where RFC 9110 / RFC 9112 allow both strict and lenient
  behavior, such as rejecting obsolete line folding or bare LF, or not
  implementing optional caching/method extensions on the minimal test server)

## Run the suite

From the repository root, run:

```sh
./uhttp/http11probe/run.sh
```

Run both native and `stdio` backends in a single pass:

```sh
HTTP11PROBE_BACKEND=both ./uhttp/http11probe/run.sh
```

By default, `run.sh`:

1. Builds and starts the dedicated conformance server
   ([server/main.go](server/main.go)) on `127.0.0.1:19702` serving `/echo`
   (request headers via `r.Header.All()`), `/cookie` (parsed cookies via
   `r.Cookies()`), `POST` body echo, and `200 OK` default responses.
2. Runs the pinned `Http11Probe` CLI via Docker (built from
   [Dockerfile](Dockerfile)), a local `.NET` 8/9/10 SDK
   (`HTTP11PROBE_USE_DOCKER=0`), or a prebuilt `Http11Probe.Cli.dll`
   (`HTTP11PROBE_DLL=/path/to/Http11Probe.Cli.dll`).
3. Writes `results.json`, `console.txt`, and `METADATA.md` to
   `${HTTP11PROBE_REPORT_DIR:-${TMPDIR:-/tmp}/uhttp-http11probe-report}`,
   replacing the output only after the run completes, and exits non-zero if any
   scored test fails or errors.

### Environment options

| Variable | Description | Default |
|---|---|---|
| `HTTP11PROBE_BACKEND` | Backend(s) to test: `native`, `stdio`, or `both` | `native` |
| `HTTP11PROBE_REPORT_DIR` | Absolute path for output report directory | `${TMPDIR:-/tmp}/uhttp-http11probe-report` |
| `HTTP11PROBE_PORT` | TCP port for the local target server | `19702` |
| `HTTP11PROBE_TIMEOUT` | Per-test connect/read timeout in seconds | `3` |
| `HTTP11PROBE_USE_DOCKER` | Runner selection: `auto`, `1` (Docker), or `0` (local `dotnet`) | `auto` |
| `HTTP11PROBE_DLL` | Path to a prebuilt `Http11Probe.Cli.dll` (skips build) | unset |
| `HTTP11PROBE_COMMIT` | Pinned upstream `Http11Probe` Git commit | `d91311da62c48bf8985818545abc29069a882eb4` |

## Reading results

- `PASS`: conforms to the RFC requirement.
- `WARN`: the RFC allows both strict and lenient behavior (counted as passing
  in the scored total).
- `FAIL`: violates a `MUST` requirement or fails a security/smuggling check and
  must be investigated.
- `ERR`: connection/transport failure during probing.
- Unscored cases (`*`): informational behavioral probes (e.g. caching/cookies)
  that do not affect the scored pass/fail ratio.
