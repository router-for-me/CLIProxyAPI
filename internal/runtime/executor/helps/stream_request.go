package helps

import (
	"io"
	"net/http"
	"sync/atomic"
)

// StreamRequestClient lets the transport keep a request until response EOF
// without retaining a consumed upload. Redirects and transport retries
// can still replay it until Client.Do returns.
type StreamRequestClient struct{ *http.Client }

func (c StreamRequestClient) Do(req *http.Request) (*http.Response, error) {
	if req.GetBody == nil || req.Body == nil || req.Body == http.NoBody {
		return c.Client.Do(req)
	}
	getBody := req.GetBody
	var replay atomic.Pointer[func() (io.ReadCloser, error)]
	replay.Store(&getBody)
	defer replay.Store(nil)
	req.Body = newStreamUpload(req.Body)
	req.GetBody = func() (io.ReadCloser, error) {
		get := replay.Load()
		if get == nil {
			return nil, io.ErrClosedPipe
		}
		body, err := (*get)()
		if err != nil {
			return nil, err
		}
		return newStreamUpload(body), nil
	}
	return c.Client.Do(req)
}

// An early response can race with an unfinished upload. Release the reader
// only on EOF, a complete WriteTo, or an explicit Close.
type streamUpload struct{ body atomic.Pointer[io.ReadCloser] }

func newStreamUpload(body io.ReadCloser) *streamUpload {
	b := &streamUpload{}
	b.body.Store(&body)
	return b
}

// HTTP/2 may wait for the response to finish before closing the request.
// Leave an empty reader for any further EOF probes by the transport.
var exhaustedUpload io.ReadCloser = http.NoBody

func (b *streamUpload) finish(r *io.ReadCloser) error {
	if r != &exhaustedUpload && b.body.CompareAndSwap(r, &exhaustedUpload) {
		return (*r).Close()
	}
	return nil
}

func (b *streamUpload) Read(p []byte) (int, error) {
	r := b.body.Load()
	if r == nil {
		return 0, io.ErrClosedPipe
	}
	n, err := (*r).Read(p)
	if err == io.EOF {
		if errClose := b.finish(r); errClose != nil {
			return n, errClose
		}
	}
	return n, err
}

func (b *streamUpload) WriteTo(w io.Writer) (int64, error) {
	r := b.body.Load()
	if r == nil {
		return 0, io.ErrClosedPipe
	}
	n, err := io.Copy(w, *r)
	if err == nil {
		err = b.finish(r)
	}
	return n, err
}

func (b *streamUpload) Close() error {
	if r := b.body.Swap(nil); r != nil {
		return (*r).Close()
	}
	return nil
}
