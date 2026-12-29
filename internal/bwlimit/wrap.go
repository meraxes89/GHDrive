package bwlimit

import (
	"context"
	"io"
)

// WrapReadCloser wraps rc so reads are sliced to MaxChunk() and charged AFTER
// each inner Read returns (zero overcharge on short TCP reads or EOF).
// If observer is non-nil, it is called with the exact byte count read.
func (l *Limiter) WrapReadCloser(ctx context.Context, rc io.ReadCloser, observer func(int64) error) io.ReadCloser {
	if rc == nil || (l == nil && observer == nil) {
		return rc
	}
	return &throttledReadCloser{
		ctx:      ctx,
		rc:       rc,
		lim:      l,
		observer: observer,
	}
}

type throttledReadCloser struct {
	ctx      context.Context
	rc       io.ReadCloser
	lim      *Limiter
	observer func(int64) error
}

func (t *throttledReadCloser) Read(p []byte) (int, error) {
	if err := t.ctx.Err(); err != nil {
		return 0, err
	}
	if t.lim != nil {
		if mc := t.lim.MaxChunk(); len(p) > mc {
			p = p[:mc]
		}
	}
	n, err := t.rc.Read(p)
	if n > 0 {
		if t.observer != nil {
			if oerr := t.observer(int64(n)); oerr != nil {
				return n, oerr
			}
		}
		if t.lim != nil {
			if werr := t.lim.WaitN(t.ctx, n); werr != nil {
				return n, werr
			}
		}
	}
	return n, err
}

func (t *throttledReadCloser) Close() error {
	return t.rc.Close()
}

// WrapReadSeeker wraps rs preserving io.ReadSeeker for Put retry rewinds.
// Reads are sliced to MaxChunk() and charged AFTER each inner Read returns.
func (l *Limiter) WrapReadSeeker(ctx context.Context, rs io.ReadSeeker, observer func(int64) error) io.ReadSeeker {
	if rs == nil || (l == nil && observer == nil) {
		return rs
	}
	return &throttledReadSeeker{
		ctx:      ctx,
		rs:       rs,
		lim:      l,
		observer: observer,
	}
}

type throttledReadSeeker struct {
	ctx      context.Context
	rs       io.ReadSeeker
	lim      *Limiter
	observer func(int64) error
}

func (t *throttledReadSeeker) Read(p []byte) (int, error) {
	if err := t.ctx.Err(); err != nil {
		return 0, err
	}
	if t.lim != nil {
		if mc := t.lim.MaxChunk(); len(p) > mc {
			p = p[:mc]
		}
	}
	n, err := t.rs.Read(p)
	if n > 0 {
		if t.observer != nil {
			if oerr := t.observer(int64(n)); oerr != nil {
				return n, oerr
			}
		}
		if t.lim != nil {
			if werr := t.lim.WaitN(t.ctx, n); werr != nil {
				return n, werr
			}
		}
	}
	return n, err
}

func (t *throttledReadSeeker) Seek(offset int64, whence int) (int64, error) {
	return t.rs.Seek(offset, whence)
}
