package idempotency

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
)

func TestResponseCapturerBoundsBuffer(t *testing.T) {
	const maxBody = 1 << 20
	const chunk = 32 << 10
	tests := []struct {
		name        string
		total       int
		wantOmitted bool
	}{
		{"small body is stored", 100, false},
		{"body at limit is stored", maxBody, false},
		{"one byte over limit streams", maxBody + 1, true},
		{"5 MB streams with bounded buffer", 5 << 20, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c := NewResponseCapturer(rec, maxBody)
			c.Header().Set("Content-Type", "application/octet-stream")
			c.Header().Set("X-Upstream-Only", "1")
			c.WriteHeader(http.StatusCreated)

			want := bytes.Repeat([]byte("abcdefgh"), tc.total/8+1)[:tc.total]
			for off := 0; off < len(want); off += chunk {
				end := min(off+chunk, len(want))
				if n, err := c.Write(want[off:end]); err != nil || n != end-off {
					t.Fatalf("write at %d: n=%d err=%v", off, n, err)
				}
				c.Flush() // httputil.ReverseProxy flushes after every write of a chunked body
				if c.body.Len() > maxBody {
					t.Fatalf("buffered %d bytes after %d written, limit %d", c.body.Len(), end, maxBody)
				}
			}

			got := c.Commit()
			if got.BodyOmitted != tc.wantOmitted {
				t.Fatalf("BodyOmitted = %v, want %v", got.BodyOmitted, tc.wantOmitted)
			}
			if tc.wantOmitted {
				if got.Body != nil || c.body.Len() != 0 {
					t.Fatalf("overflowed capture still holds %d+%d bytes", len(got.Body), c.body.Len())
				}
			} else if !bytes.Equal(got.Body, want) {
				t.Fatalf("captured body: %d bytes, want %d", len(got.Body), len(want))
			}
			if got.StatusCode != http.StatusCreated || got.Headers["Content-Type"] != "application/octet-stream" {
				t.Fatalf("captured status/headers = %d %v", got.StatusCode, got.Headers)
			}
			if _, ok := got.Headers["X-Upstream-Only"]; ok {
				t.Fatal("non-allowlisted header captured for replay")
			}

			// The client always gets the full response, unchanged.
			if rec.Code != http.StatusCreated {
				t.Fatalf("client status = %d, want 201", rec.Code)
			}
			if rec.Header().Get("X-Upstream-Only") != "1" {
				t.Fatal("client lost upstream header")
			}
			if !bytes.Equal(rec.Body.Bytes(), want) {
				t.Fatalf("client body: %d bytes, want %d", rec.Body.Len(), len(want))
			}
		})
	}
}

func TestResponseCapturerFlushBeforeCommitKeepsStatus(t *testing.T) {
	rec := httptest.NewRecorder()
	c := NewResponseCapturer(rec, 1<<20)
	c.WriteHeader(http.StatusAccepted)
	_, _ = c.Write([]byte("partial"))
	c.Flush()
	if rec.Flushed {
		t.Fatal("flush while buffering sent the response before the status was applied")
	}
	c.Commit()
	if rec.Code != http.StatusAccepted || rec.Body.String() != "partial" {
		t.Fatalf("client got %d %q, want 202 \"partial\"", rec.Code, rec.Body.String())
	}
}

func TestWriteClaimResponseBodyOmittedHeader(t *testing.T) {
	for _, omitted := range []bool{false, true} {
		rec := httptest.NewRecorder()
		WriteClaimResponse(rec, &ClaimResponse{
			Result:      ResultReplay,
			HTTPStatus:  http.StatusCreated,
			Headers:     map[string]string{"Content-Type": "application/json"},
			BodyOmitted: omitted,
		})
		if rec.Code != http.StatusCreated || rec.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("omitted=%v: replay %d %v", omitted, rec.Code, rec.Header())
		}
		got := rec.Header().Get(BodyOmittedHeader)
		if omitted && got != "true" || !omitted && got != "" {
			t.Fatalf("omitted=%v: %s = %q", omitted, BodyOmittedHeader, got)
		}
	}
}

// Upstream trailers on a streamed (over-limit) response must still reach the
// client: httputil.ReverseProxy sets the trailer values on Header() after the
// body has been copied.
func TestResponseCapturerStreamingKeepsTrailers(t *testing.T) {
	const maxBody = 1 << 10
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Trailer", "X-Checksum")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write(bytes.Repeat([]byte("x"), 4*maxBody))
		w.Header().Set("X-Checksum", "abc123")
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	proxy := httputil.NewSingleHostReverseProxy(target)

	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := NewResponseCapturer(w, maxBody)
		proxy.ServeHTTP(c, r)
		if got := c.Commit(); !got.BodyOmitted {
			t.Error("expected the over-limit body to stream")
		}
	}))
	defer front.Close()

	resp, err := http.Get(front.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated || len(body) != 4*maxBody {
		t.Fatalf("client got %d with %d bytes", resp.StatusCode, len(body))
	}
	if got := resp.Trailer.Get("X-Checksum"); got != "abc123" {
		t.Fatalf("trailer X-Checksum = %q, want abc123", got)
	}
}

func TestRetryAfterSecondsRoundsUp(t *testing.T) {
	for _, tc := range []struct{ ms, want int64 }{
		{1, 1}, {900, 1}, {999, 1}, {1000, 1}, {1001, 2}, {1999, 2}, {2000, 2}, {2001, 3},
	} {
		if got := retryAfterSeconds(tc.ms); got != tc.want {
			t.Errorf("retryAfterSeconds(%d) = %d, want %d", tc.ms, got, tc.want)
		}
	}
}

func TestWriteClaimResponseInProgressRetryAfter(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteClaimResponse(rec, &ClaimResponse{Result: ResultInProgress, RetryAfterMs: 900})
	if got := rec.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After for 900ms = %q, want 1", got)
	}
	rec = httptest.NewRecorder()
	WriteClaimResponse(rec, &ClaimResponse{Result: ResultInProgress, RetryAfterMs: 1001})
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After for 1001ms = %q, want 2", got)
	}
}
