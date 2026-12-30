package engine

import (
	"container/list"
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/manifest"
	"github.com/meraxes89/GHDrive/internal/pack"
	"github.com/meraxes89/GHDrive/internal/volume"
)

// DefaultFrameCacheMaxBytes bounds the RAM used by decrypted AEAD frames in serve mode.
const DefaultFrameCacheMaxBytes int64 = 64 * 1024 * 1024

type frameCacheKey struct {
	blobID   [32]byte
	frameIdx uint64
}

type frameCacheEntry struct {
	key  frameCacheKey
	data []byte
	elem *list.Element
}

type inflightFrame struct {
	done chan struct{}
	data []byte
	err  error
}

// FrameCache is a bounded, concurrency-safe LRU cache of decrypted AEAD frames
// with built-in singleflight coalescing. Close zeroes all cached plaintext bytes.
type FrameCache struct {
	mu       sync.Mutex
	maxBytes int64
	curBytes int64
	closed   bool
	entries  map[frameCacheKey]*frameCacheEntry
	lru      *list.List
	inflight map[frameCacheKey]*inflightFrame
}

// NewFrameCache creates a FrameCache bounded to maxBytes (defaults to 64 MiB if <= 0).
func NewFrameCache(maxBytes int64) *FrameCache {
	if maxBytes <= 0 {
		maxBytes = DefaultFrameCacheMaxBytes
	}
	return &FrameCache{
		maxBytes: maxBytes,
		entries:  make(map[frameCacheKey]*frameCacheEntry),
		lru:      list.New(),
		inflight: make(map[frameCacheKey]*inflightFrame),
	}
}

// Close zeroes all cached plaintext frame slices and empties the cache.
func (c *FrameCache) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for k, ent := range c.entries {
		clear(ent.data)
		delete(c.entries, k)
	}
	c.lru.Init()
	c.curBytes = 0
}

func (c *FrameCache) get(k frameCacheKey) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, false
	}
	ent, ok := c.entries[k]
	if !ok {
		return nil, false
	}
	c.lru.MoveToFront(ent.elem)
	cp := make([]byte, len(ent.data))
	copy(cp, ent.data)
	return cp, true
}

func (c *FrameCache) put(k frameCacheKey, plain []byte) {
	if c == nil || int64(len(plain)) > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if ent, ok := c.entries[k]; ok {
		c.curBytes -= int64(len(ent.data))
		clear(ent.data)
		ent.data = make([]byte, len(plain))
		copy(ent.data, plain)
		c.curBytes += int64(len(ent.data))
		c.lru.MoveToFront(ent.elem)
	} else {
		stored := make([]byte, len(plain))
		copy(stored, plain)
		ent := &frameCacheEntry{key: k, data: stored}
		ent.elem = c.lru.PushFront(ent)
		c.entries[k] = ent
		c.curBytes += int64(len(stored))
	}
	for c.curBytes > c.maxBytes && c.lru.Len() > 0 {
		back := c.lru.Back()
		ent := back.Value.(*frameCacheEntry)
		c.lru.Remove(back)
		delete(c.entries, ent.key)
		c.curBytes -= int64(len(ent.data))
		clear(ent.data)
	}
}

// load returns cached frame plaintext or coalesces concurrent callers via singleflight.
func (c *FrameCache) load(k frameCacheKey, fn func() ([]byte, error)) ([]byte, error) {
	if c == nil {
		return fn()
	}
	if data, ok := c.get(k); ok {
		return data, nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, io.ErrClosedPipe
	}
	if ent, ok := c.entries[k]; ok {
		c.lru.MoveToFront(ent.elem)
		cp := make([]byte, len(ent.data))
		copy(cp, ent.data)
		c.mu.Unlock()
		return cp, nil
	}
	if call, ok := c.inflight[k]; ok {
		c.mu.Unlock()
		<-call.done
		if call.err != nil {
			return nil, call.err
		}
		cp := make([]byte, len(call.data))
		copy(cp, call.data)
		return cp, nil
	}
	call := &inflightFrame{done: make(chan struct{})}
	c.inflight[k] = call
	c.mu.Unlock()

	data, err := fn()
	call.data = data
	call.err = err

	c.mu.Lock()
	delete(c.inflight, k)
	c.mu.Unlock()
	close(call.done)

	if err != nil {
		return nil, err
	}
	c.put(k, data)
	cp := make([]byte, len(data))
	copy(cp, data)
	return cp, nil
}

// RemoteFile implements io.ReadSeekCloser over an encrypted GHDrive file using
// HTTP Range requests against S2 AEAD frames and an optional FrameCache.
type RemoteFile struct {
	ctx     context.Context
	eng     *Engine
	entry   manifest.FileEntry
	cache   *FrameCache
	pos     int64
	headers map[[32]byte]crypto.Header
	closed  bool
}

// OpenFile opens logicalPath for random-access streaming reads without
// buffering the whole file in memory or on disk.
func (e *Engine) OpenFile(ctx context.Context, logicalPath string, cache *FrameCache) (*RemoteFile, error) {
	lp := normalizeRemotePrefix(logicalPath)
	if err := manifest.ValidateLogicalPath(lp); err != nil {
		return nil, err
	}
	entry, ok, err := e.deps.Manifest.Index.Entries().Get(lp)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, os.ErrNotExist
	}
	if entry.Kind != manifest.KindFile {
		return nil, fmt.Errorf("%w: %s", ErrNotAFile, lp)
	}
	return &RemoteFile{
		ctx:     ctx,
		eng:     e,
		entry:   entry,
		cache:   cache,
		headers: make(map[[32]byte]crypto.Header),
	}, nil
}

func (f *RemoteFile) Size() int64           { return f.entry.Size }
func (f *RemoteFile) ModTime() time.Time    { return time.Unix(0, f.entry.ModTimeNS) }
func (f *RemoteFile) ContentHash() [32]byte { return f.entry.ContentHash }
func (f *RemoteFile) Path() string          { return f.entry.Path }
func (f *RemoteFile) Close() error          { f.closed = true; return nil }

func (f *RemoteFile) Seek(offset int64, whence int) (int64, error) {
	if f.closed {
		return 0, os.ErrClosed
	}
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = f.pos + offset
	case io.SeekEnd:
		next = f.entry.Size + offset
	default:
		return 0, fmt.Errorf("engine: invalid seek whence %d", whence)
	}
	if next < 0 {
		return 0, fmt.Errorf("engine: negative seek offset %d", next)
	}
	f.pos = next
	return f.pos, nil
}

func (f *RemoteFile) Read(p []byte) (int, error) {
	if f.closed {
		return 0, os.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	if f.pos >= f.entry.Size || f.entry.Size == 0 || len(f.entry.Refs) == 0 {
		return 0, io.EOF
	}
	if f.ctx.Err() != nil {
		return 0, f.ctx.Err()
	}

	// Locate ref covering f.pos.
	var refStart int64
	var active *pack.BlobRef
	for i := range f.entry.Refs {
		r := &f.entry.Refs[i]
		if f.pos < refStart+r.Length {
			active = r
			break
		}
		refStart += r.Length
	}
	if active == nil {
		return 0, io.EOF
	}

	blobPlainOff := active.Offset + (f.pos - refStart)
	refRemaining := (refStart + active.Length) - f.pos

	hdr, err := f.blobHeader(active.BlobID)
	if err != nil {
		return 0, err
	}
	fs := int64(hdr.FrameSize)
	frameIdx := uint64(blobPlainOff / fs)
	inFrameOff := int(blobPlainOff % fs)

	plain, err := f.fetchFrame(active.BlobID, hdr, frameIdx)
	if err != nil {
		return 0, err
	}
	if inFrameOff >= len(plain) {
		return 0, fmt.Errorf("%w: frame %d shorter than offset %d", ErrCorruptData, frameIdx, inFrameOff)
	}
	avail := plain[inFrameOff:]
	if int64(len(avail)) > refRemaining {
		avail = avail[:refRemaining]
	}
	n := copy(p, avail)
	f.pos += int64(n)
	return n, nil
}

func (f *RemoteFile) blobHeader(blobID [32]byte) (crypto.Header, error) {
	if h, ok := f.headers[blobID]; ok {
		return h, nil
	}
	replicas, _, err := selectReplicas(f.eng.deps.Manifest.Index, blobID)
	if err != nil {
		return crypto.Header{}, err
	}
	assetName := volume.FormatDataAssetName(blobID)
	var lastErr error
	for _, rep := range replicas {
		rc, _, gerr := f.eng.deps.Store.GetRange(f.ctx, rep.ReleaseTag, assetName, 0, int64(crypto.HeaderSize)-1)
		if gerr != nil {
			lastErr = gerr
			continue
		}
		hdr, derr := crypto.DecodeHeader(rc)
		_ = rc.Close()
		if derr != nil {
			lastErr = fmt.Errorf("%w: %v", ErrCorruptData, derr)
			continue
		}
		f.headers[blobID] = hdr
		return hdr, nil
	}
	return crypto.Header{}, lastErr
}

func (f *RemoteFile) fetchFrame(blobID [32]byte, hdr crypto.Header, frameIdx uint64) ([]byte, error) {
	key := frameCacheKey{blobID: blobID, frameIdx: frameIdx}
	return f.cache.load(key, func() ([]byte, error) {
		fr, err := crypto.FrameRangeFor(int64(frameIdx)*int64(hdr.FrameSize), int64(hdr.FrameSize), hdr.FrameSize)
		if err != nil {
			return nil, err
		}
		replicas, _, err := selectReplicas(f.eng.deps.Manifest.Index, blobID)
		if err != nil {
			return nil, err
		}
		assetName := volume.FormatDataAssetName(blobID)
		var lastErr error
		for _, rep := range replicas {
			rc, _, gerr := f.eng.deps.Store.GetRange(f.ctx, rep.ReleaseTag, assetName, fr.StartByte, fr.EndByte)
			if gerr != nil {
				lastErr = gerr
				continue
			}
			encFrame, rerr := io.ReadAll(io.LimitReader(rc, crypto.EncFrameStride(hdr.FrameSize)+1))
			_ = rc.Close()
			if rerr != nil {
				lastErr = rerr
				continue
			}
			plain, _, derr := crypto.DecryptFrameAt(hdr, f.eng.deps.Keyring, crypto.PurposeData, blobID, frameIdx, encFrame, nil)
			if derr != nil {
				lastErr = fmt.Errorf("%w: %v", ErrCorruptData, derr)
				continue
			}
			return plain, nil
		}
		return nil, lastErr
	})
}
