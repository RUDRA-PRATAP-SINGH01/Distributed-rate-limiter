package idempotency

import (
	"bufio"
	"bytes"
	"net"
	"net/http"
)

// CapturedResponse holds an upstream response for idempotency storage.
type CapturedResponse struct {
	StatusCode  int
	Headers     map[string]string
	Body        []byte
	BodyOmitted bool // body exceeded the capture limit and was streamed, not kept
}

// ResponseCapturer wraps http.ResponseWriter and records status, headers, and body.
//
// The body is buffered up to maxBody bytes so it can be stored for replay. The
// first write past that limit sends the status, headers and buffered bytes to
// the client, drops the buffer and streams the rest straight through: the
// client always gets the full body, memory stays bounded at maxBody.
type ResponseCapturer struct {
	http.ResponseWriter
	status      int
	headers     http.Header
	body        bytes.Buffer
	maxBody     int64
	wroteHeader bool
	streaming   bool // limit exceeded; headers sent, body passes through
}

// NewResponseCapturer records an upstream response for idempotent completion,
// keeping at most maxBody bytes of body.
func NewResponseCapturer(w http.ResponseWriter, maxBody int64) *ResponseCapturer {
	return &ResponseCapturer{
		ResponseWriter: w,
		status:         http.StatusOK,
		headers:        make(http.Header),
		maxBody:        maxBody,
	}
}

// Header returns the captured headers. Once streaming, the captured headers
// were already sent, so later changes (ReverseProxy sets trailer values after
// the body) go to the real writer.
func (c *ResponseCapturer) Header() http.Header {
	if c.streaming {
		return c.ResponseWriter.Header()
	}
	return c.headers
}

func (c *ResponseCapturer) WriteHeader(code int) {
	if c.wroteHeader {
		return
	}
	c.wroteHeader = true
	c.status = code
}

func (c *ResponseCapturer) Write(b []byte) (int, error) {
	if !c.wroteHeader {
		c.WriteHeader(http.StatusOK)
	}
	if c.streaming {
		return c.ResponseWriter.Write(b)
	}
	if int64(c.body.Len()+len(b)) <= c.maxBody {
		return c.body.Write(b)
	}
	c.streaming = true
	c.sendHeader()
	buffered := c.body.Bytes()
	c.body = bytes.Buffer{}
	if len(buffered) > 0 {
		if _, err := c.ResponseWriter.Write(buffered); err != nil {
			return 0, err
		}
	}
	return c.ResponseWriter.Write(b)
}

// Flush only reaches the client once the capturer is streaming; while the body
// is still buffered there is nothing to flush, and flushing would send the
// headers before the upstream status is applied.
func (c *ResponseCapturer) Flush() {
	if !c.streaming {
		return
	}
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (c *ResponseCapturer) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := c.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

// sendHeader copies the captured headers and status to the underlying writer.
func (c *ResponseCapturer) sendHeader() {
	for k, vals := range c.headers {
		for _, v := range vals {
			c.ResponseWriter.Header().Add(k, v)
		}
	}
	c.ResponseWriter.WriteHeader(c.status)
}

// Commit writes the buffered response to the underlying writer (a no-op once
// streaming, the client already has it) and returns what can be stored.
func (c *ResponseCapturer) Commit() CapturedResponse {
	if !c.wroteHeader {
		c.WriteHeader(http.StatusOK)
	}
	captured := CapturedResponse{
		StatusCode:  c.status,
		Headers:     FilterReplayHeaders(c.headers),
		BodyOmitted: c.streaming,
	}
	if c.streaming {
		return captured
	}
	c.sendHeader()
	if c.body.Len() > 0 {
		_, _ = c.ResponseWriter.Write(c.body.Bytes())
	}
	captured.Body = append([]byte(nil), c.body.Bytes()...)
	return captured
}

// Interrupted returns what can be stored when the response was cut off after
// the upstream status arrived (client gone or upstream read error mid-body):
// status and headers, body omitted. ok is false if no status was received.
func (c *ResponseCapturer) Interrupted() (CapturedResponse, bool) {
	if !c.wroteHeader {
		return CapturedResponse{}, false
	}
	return CapturedResponse{
		StatusCode:  c.status,
		Headers:     FilterReplayHeaders(c.headers),
		BodyOmitted: true,
	}, true
}
