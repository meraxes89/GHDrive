package storage

import (
	"context"
	"io"

	"github.com/meraxes89/GHDrive/internal/bwlimit"
)

// WireObserver receives exact wire bytes read or written on the data plane.
// Returning a non-nil error aborts the stream (e.g. hard --max-transfer cutoff).
type WireObserver func(n int64) error

// MeterOptions configures a MeteredStore decorator.
type MeterOptions struct {
	BW        *bwlimit.DualLimiter
	OnTxBytes WireObserver
	OnRxBytes WireObserver
}

// MeteredStore decorates any BlobStore (GitHubReleaseStore or LocalFSStore)
// to enforce data-plane bandwidth throttling and exact wire byte accounting
// (including Put retry rewinds) outside IdleTimeoutReader.
type MeteredStore struct {
	inner BlobStore
	opts  MeterOptions
}

// NewMeteredStore wraps inner with bandwidth throttling and wire observers.
func NewMeteredStore(inner BlobStore, opts MeterOptions) BlobStore {
	if inner == nil {
		return nil
	}
	if opts.BW == nil && opts.OnTxBytes == nil && opts.OnRxBytes == nil {
		return inner
	}
	return &MeteredStore{inner: inner, opts: opts}
}

func (m *MeteredStore) Capabilities() Capabilities { return m.inner.Capabilities() }
func (m *MeteredStore) VerifyAccess(ctx context.Context) error {
	return m.inner.VerifyAccess(ctx)
}
func (m *MeteredStore) EnsureVolume(ctx context.Context, volumeTag string) (VolumeInfo, error) {
	return m.inner.EnsureVolume(ctx, volumeTag)
}
func (m *MeteredStore) ListVolumes(ctx context.Context, prefix string) ([]VolumeInfo, error) {
	return m.inner.ListVolumes(ctx, prefix)
}
func (m *MeteredStore) List(ctx context.Context, volumeTag string) ([]AssetInfo, error) {
	return m.inner.List(ctx, volumeTag)
}
func (m *MeteredStore) Stats() Stats { return m.inner.Stats() }
func (m *MeteredStore) Head(ctx context.Context, volumeTag, name string) (AssetInfo, error) {
	return m.inner.Head(ctx, volumeTag, name)
}
func (m *MeteredStore) Delete(ctx context.Context, volumeTag, name string) error {
	return m.inner.Delete(ctx, volumeTag, name)
}
func (m *MeteredStore) DeleteVolume(ctx context.Context, volumeTag string) error {
	return m.inner.DeleteVolume(ctx, volumeTag)
}
func (m *MeteredStore) Close() error { return m.inner.Close() }

// Inner exposes the wrapped BlobStore (e.g. for optional InspectRepo checks).
func (m *MeteredStore) Inner() BlobStore { return m.inner }

func (m *MeteredStore) Put(ctx context.Context, volumeTag, name string, body io.ReadSeeker, opts PutOptions) (AssetInfo, error) {
	var tx *bwlimit.Limiter
	if m.opts.BW != nil {
		tx = m.opts.BW.Tx
	}
	wrapped := tx.WrapReadSeeker(ctx, body, m.opts.OnTxBytes)
	return m.inner.Put(ctx, volumeTag, name, wrapped, opts)
}

func (m *MeteredStore) Get(ctx context.Context, volumeTag, name string) (io.ReadCloser, AssetInfo, error) {
	rc, info, err := m.inner.Get(ctx, volumeTag, name)
	if err != nil {
		return nil, info, err
	}
	var rx *bwlimit.Limiter
	if m.opts.BW != nil {
		rx = m.opts.BW.Rx
	}
	return rx.WrapReadCloser(ctx, rc, m.opts.OnRxBytes), info, nil
}

func (m *MeteredStore) GetRange(ctx context.Context, volumeTag, name string, start, end int64) (io.ReadCloser, RangeInfo, error) {
	rc, info, err := m.inner.GetRange(ctx, volumeTag, name, start, end)
	if err != nil {
		return nil, info, err
	}
	var rx *bwlimit.Limiter
	if m.opts.BW != nil {
		rx = m.opts.BW.Rx
	}
	return rx.WrapReadCloser(ctx, rc, m.opts.OnRxBytes), info, nil
}
