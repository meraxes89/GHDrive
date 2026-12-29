package crypto

import "sync"

// frameBuf wraps a reusable byte slice behind a pointer so sync.Pool.Put never
// allocates a slice header box.
type frameBuf struct {
	b []byte
}

var defaultBufPool = sync.Pool{
	New: func() any {
		return &frameBuf{b: make([]byte, 0, DefaultFrameSize)}
	},
}

var defaultEncBufPool = sync.Pool{
	New: func() any {
		return &frameBuf{b: make([]byte, 0, FrameHeaderSize+DefaultFrameSize+TagSize)}
	},
}

func getPlainBuf(size int) *frameBuf {
	if size <= DefaultFrameSize {
		fb := defaultBufPool.Get().(*frameBuf)
		fb.b = fb.b[:0]
		return fb
	}
	return &frameBuf{b: make([]byte, 0, size)}
}

// putPlainBuf wipes the backing buffer before returning it to the pool.
func putPlainBuf(fb *frameBuf) {
	if fb == nil {
		return
	}
	full := fb.b[:cap(fb.b)]
	clear(full)
	fb.b = fb.b[:0]
	if cap(fb.b) == DefaultFrameSize {
		defaultBufPool.Put(fb)
	}
}

func getEncBuf(size int) *frameBuf {
	const defaultCap = FrameHeaderSize + DefaultFrameSize + TagSize
	if size <= defaultCap {
		fb := defaultEncBufPool.Get().(*frameBuf)
		fb.b = fb.b[:0]
		return fb
	}
	return &frameBuf{b: make([]byte, 0, size)}
}

func putEncBuf(fb *frameBuf) {
	if fb == nil {
		return
	}
	fb.b = fb.b[:0]
	if cap(fb.b) == FrameHeaderSize+DefaultFrameSize+TagSize {
		defaultEncBufPool.Put(fb)
	}
}
