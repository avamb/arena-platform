package httpserver

// maxRequestHeaderBytes bounds the request line and headers of one request
// (net/http adds 4 KB of its own on top and answers 431 above that). The
// largest headers arena reads are a JWT and the site cookies, a few KB; long
// values (launch data, refresh tokens, signed requests) travel in bodies.
const maxRequestHeaderBytes = 64 << 10
