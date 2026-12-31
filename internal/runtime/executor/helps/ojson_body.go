package helps

import (
	"io"
	"net/http"
	"sync"

	"github.com/MoeForge/moego/ojson"
)

// NewOJSONDocBody returns a ReadCloser (and WriterTo) that streams doc directly
// without materializing a contiguous []byte copy. Callers must not mutate doc
// or call mutating Doc methods such as Get while the body may be read.
func NewOJSONDocBody(doc *ojson.Doc) io.ReadCloser {
	if doc == nil || doc.Len() == 0 {
		return http.NoBody
	}
	return &ojsonDocReadCloser{doc: doc}
}

// SetOJSONDocRequestBody attaches doc to req with an exact ContentLength and a
// replayable GetBody without allocating a full serialized byte slice.
func SetOJSONDocRequestBody(req *http.Request, doc *ojson.Doc) {
	if req == nil {
		return
	}
	if doc == nil || doc.Len() == 0 {
		req.Body = http.NoBody
		req.ContentLength = 0
		req.GetBody = func() (io.ReadCloser, error) {
			return http.NoBody, nil
		}
		return
	}
	req.Body = NewOJSONDocBody(doc)
	req.ContentLength = int64(doc.Len())
	req.GetBody = func() (io.ReadCloser, error) {
		return NewOJSONDocBody(doc), nil
	}
}

type ojsonDocReadCloser struct {
	mu     sync.Mutex
	doc    *ojson.Doc
	pr     *io.PipeReader
	done   chan struct{}
	closed bool
}

func (r *ojsonDocReadCloser) Read(p []byte) (int, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	pr := r.pr
	if pr == nil {
		doc := r.doc
		if doc == nil {
			r.mu.Unlock()
			return 0, io.EOF
		}
		if len(p) == 0 {
			r.mu.Unlock()
			return 0, nil
		}
		var pw *io.PipeWriter
		pr, pw = io.Pipe()
		done := make(chan struct{})
		r.pr = pr
		r.done = done
		r.doc = nil
		go func() {
			defer close(done)
			_, errWrite := doc.WriteTo(pw)
			_ = pw.CloseWithError(errWrite)
		}()
	} else if len(p) == 0 {
		r.mu.Unlock()
		return 0, nil
	}
	r.mu.Unlock()
	return pr.Read(p)
}

func (r *ojsonDocReadCloser) WriteTo(w io.Writer) (int64, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if r.pr == nil {
		doc := r.doc
		r.doc = nil
		r.mu.Unlock()
		if doc == nil {
			return 0, nil
		}
		return doc.WriteTo(w)
	}
	pr := r.pr
	r.mu.Unlock()
	return io.Copy(w, pr)
}

func (r *ojsonDocReadCloser) Close() error {
	r.mu.Lock()
	if r.closed {
		done := r.done
		r.mu.Unlock()
		if done != nil {
			<-done
		}
		return nil
	}
	r.closed = true
	r.doc = nil
	pr := r.pr
	done := r.done
	r.mu.Unlock()

	var errClose error
	if pr != nil {
		errClose = pr.Close()
	}
	if done != nil {
		<-done
	}
	return errClose
}
