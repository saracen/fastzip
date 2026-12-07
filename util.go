package fastzip

import (
	"context"
	"io"
	"sync/atomic"
)

func dclose(c io.Closer, err *error) {
	if cerr := c.Close(); cerr != nil && *err == nil {
		*err = cerr
	}
}

func incOnSuccess(inc *int64, err error) {
	if err == nil {
		atomic.AddInt64(inc, 1)
	}
}

// ctxWriter stops a copy once ctx is done. The staging copy uses it rather
// than countWriter because Written counts bytes written to the archive, and
// staged bytes are counted when they are copied into it.
type ctxWriter struct {
	w   io.Writer
	ctx context.Context
}

func (w ctxWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.w.Write(p)
}

type countWriter struct {
	w       io.Writer
	written *int64
	ctx     context.Context
}

func (w countWriter) Write(p []byte) (n int, err error) {
	if err = w.ctx.Err(); err == nil {
		n, err = w.w.Write(p)

		atomic.AddInt64(w.written, int64(n))
	}
	return n, err
}
