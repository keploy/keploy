# Captured HTTP wire corpus

Real HTTP/1.1 request/response byte streams captured from curl
against a local Go `net/http` server through a logging TCP tap —
the seed material for the framing fuzzers
(`framing_fuzz_test.go`) and the `TestCapturedCorpusFraming`
replay test beside it.

## How these were captured

Server routes (stdlib `net/http`, no dependencies): `/chunked`
(flush-written chunks), `/gzip` (gzip body), `/nocontent` (204),
`/redirect` (302), `/echo` (request-body echo). A ~50-line Python
TCP tap forwarded localhost:18080 → server :19090 and logged each
direction per connection; curl drove one request per connection:

| Capture | Request |
| --- | --- |
| `req-chunked` / `resp-chunked` | `GET /chunked` |
| `req-gzip` / `resp-gzip` | `GET /gzip` with `Accept-Encoding: gzip` |
| `req-nocontent` / `resp-nocontent` | `GET /nocontent` (204) |
| `req-redirect` / `resp-redirect` | `GET /redirect` (302, not followed) |
| `req-head` / `resp-head` | `HEAD /chunked` |
| `req-post-cl` / `resp-post-cl` | `POST /echo`, `Content-Length` JSON body |
| `req-post-chunked` / `resp-post-chunked` | `POST /echo`, `Transfer-Encoding: chunked` |

No credentials or payloads beyond the throwaway strings above;
`Date` headers vary by capture time and are part of the bytes.

The `req-*.bin` files are also installed as seed corpus under
`../fuzz/FuzzRequestFraming/` (Go runs seed corpus inputs as unit
tests), so `go test -fuzz FuzzRequestFraming` starts from real
client framing instead of only synthetic oracle rows.
