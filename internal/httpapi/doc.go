// Package httpapi is the HTTP surface (src/server/http): its own router, the route table, the
// middleware and the REST handlers.
//
// The router matches raw path segments with {param} (set with Request.SetPathValue), answers
// HEAD wherever GET is, never cleans a path or redirects, answers a path with no route 404 and a
// known path with the wrong method 405 (both as JSON), and records the matched pattern for the
// request log. The middleware, outermost first: security headers (nosniff, no-referrer, DENY,
// Myllra-Version and Myller-Version, Cache-Control: no-store except /healthz, the fonts and
// the icons), the request log
// (method, route pattern, status, ms; never a query string, header or body), the 35-second limit
// (a context deadline; 503 JSON if nothing was written yet; streams are not cut), and the 64 KiB
// body limit.
//
// The route table is declarative: each entry names the method, the pattern, what authenticates
// it, how the body is read, which core method runs and which status answers. Handlers run no SQL.
package httpapi
