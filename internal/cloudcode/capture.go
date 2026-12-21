package cloudcode

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Capture turns on the recording of generation calls: each one's request
// as agy sent it and the response as Google answered, for debugging. The
// zero value is never used; a nil Capture is the proxy's off state.
type Capture struct {
	// ResponseLimit is the most response bytes kept per call; more are
	// dropped and the call is marked truncated.
	ResponseLimit int64
	// Begin runs when a call that serves a session starts, and returns
	// the tag saved with the call.
	Begin func(account, session string) (tag string)
	// Save receives each call once its response ended.
	Save func(Captured)
}

// Captured is a finished generation call.
type Captured struct {
	At      time.Time
	Account string
	Session string
	// Tag is what Begin returned when the call started.
	Tag string
	// Seq is the call's number within its trajectory.
	Seq    int
	Model  string
	Status int
	// Request is the body agy sent, Response the body Google answered
	// (empty when the call never reached Google).
	Request  []byte
	Response []byte
	// ResponseTruncated is set when Response lost its end to the limit.
	ResponseTruncated bool
}

// SetCapture starts the recording of generation calls with c, or stops it
// when c is nil. Calls already in flight finish under the setting they
// began with.
func (s *Server) SetCapture(c *Capture) { s.capture.Store(c) }

// pendingCapture is a generation call being recorded.
type pendingCapture struct {
	capture *Capture
	call    Captured
}

// beginCapture starts recording a generation call of the session, or
// returns nil when recording is off.
func (s *Server) beginCapture(account, session, requestID, model string, request []byte) *pendingCapture {
	c := s.capture.Load()
	if c == nil {
		return nil
	}
	p := &pendingCapture{capture: c, call: Captured{
		At: time.Now(), Account: account, Session: session, Model: model, Request: request,
		Tag: c.Begin(account, session),
	}}
	slash := strings.LastIndexByte(requestID, '/')
	seq, err := strconv.Atoi(requestID[slash+1:])
	if err != nil {
		s.log.Warn("generation call number unreadable", "account", account, "request_id", requestID, "err", err)
	}
	p.call.Seq = seq
	return p
}

// finish saves the call once, with the response bytes that were kept.
func (p *pendingCapture) finish(status int, response []byte, truncated bool) {
	p.call.Status, p.call.Response, p.call.ResponseTruncated = status, response, truncated
	p.capture.Save(p.call)
}

var errCaptureLimit = errors.New("capture limit reached")

// limitedBuffer keeps the first limit bytes written to it and reports whether
// additional bytes were dropped. Once truncated, Write returns errCaptureLimit
// so a streaming gunzip reader stops decompressing further bytes.
type limitedBuffer struct {
	limit     int64
	buf       bytes.Buffer
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	room := l.limit - int64(l.buf.Len())
	switch {
	case int64(len(p)) <= room:
		l.buf.Write(p)
		return len(p), nil
	case room > 0:
		l.buf.Write(p[:room])
		l.truncated = true
		return int(room), errCaptureLimit
	default:
		if len(p) > 0 {
			l.truncated = true
			return 0, errCaptureLimit
		}
		return 0, nil
	}
}

// recordingBody passes a response body through to agy unchanged and keeps the
// first limit decoded bytes; it saves the call when the body ends or closes.
type recordingBody struct {
	io.ReadCloser
	pending *pendingCapture
	status  int
	kept    *limitedBuffer
	in      io.WriteCloser
	done    <-chan struct{}
	once    sync.Once
}

func newRecordingBody(body io.ReadCloser, pending *pendingCapture, status int, encoding string) *recordingBody {
	kept := &limitedBuffer{limit: pending.capture.ResponseLimit}
	done := make(chan struct{})
	var in io.WriteCloser
	if strings.EqualFold(strings.TrimSpace(encoding), "gzip") {
		pr, pw := io.Pipe()
		go func() {
			defer close(done)
			if zr, err := gzip.NewReader(pr); err == nil {
				_, _ = io.Copy(kept, zr)
				_ = zr.Close()
			}
			// Drain remaining compressed bytes so Read never blocks on pw.Write.
			_, _ = io.Copy(io.Discard, pr)
		}()
		in = pw
	} else {
		close(done)
		in = nopWriteCloser{kept}
	}
	return &recordingBody{
		ReadCloser: body,
		pending:    pending,
		status:     status,
		kept:       kept,
		in:         in,
		done:       done,
	}
}

func (b *recordingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		_, _ = b.in.Write(p[:n])
	}
	if err != nil {
		b.save()
	}
	return n, err
}

func (b *recordingBody) Close() error {
	b.save()
	return b.ReadCloser.Close()
}

func (b *recordingBody) save() {
	b.once.Do(func() {
		_ = b.in.Close()
		<-b.done
		b.pending.finish(b.status, b.kept.buf.Bytes(), b.kept.truncated)
	})
}
