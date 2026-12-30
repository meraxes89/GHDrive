package manifest

import (
	"bytes"
	"context"
	"errors"
	"os"

	"github.com/meraxes89/GHDrive/internal/crypto"
	"github.com/meraxes89/GHDrive/internal/storage"
)

// outboxFlusher uploads pending local outbox events in seq order and applies
// them locally once confirmed remote.
type outboxFlusher struct {
	store    storage.BlobStore
	keyring  *crypto.Keyring
	idx      *Index
	deviceID string
}

func (f outboxFlusher) flush(ctx context.Context) (int, error) {
	records, err := f.idx.Outbox().List()
	if err != nil {
		return 0, err
	}
	pushed := 0
	for _, rec := range records {
		if _, err := f.upload(ctx, rec); err != nil {
			return pushed, err
		}
		pushed++
	}
	return pushed, nil
}

func (f outboxFlusher) upload(ctx context.Context, rec OutboxRecord) (*Event, error) {
	outbox := f.idx.Outbox()
	data, err := os.ReadFile(rec.EncPath)
	if err != nil {
		_ = outbox.UpdateError(rec.Seq, err.Error())
		return nil, err
	}
	if _, err := f.store.EnsureVolume(ctx, rec.ReleaseTag); err != nil {
		_ = outbox.UpdateError(rec.Seq, err.Error())
		return nil, err
	}
	if _, err := f.store.Put(ctx, rec.ReleaseTag, rec.AssetName, bytes.NewReader(data), storage.PutOptions{
		Size:        int64(len(data)),
		ContentType: "application/octet-stream",
	}); err != nil {
		var exists *storage.AlreadyExistsError
		if !errors.As(err, &exists) || exists.Existing.Size != int64(len(data)) {
			_ = outbox.UpdateError(rec.Seq, err.Error())
			return nil, err
		}
	}

	plain, err := DecryptMetaBlob(f.keyring, "meta", rec.AssetName, data, MaxEventPlainBytes)
	if err != nil {
		return nil, err
	}
	ev, err := DecodeEvent(plain)
	if err != nil {
		return nil, err
	}
	if err := f.idx.ApplyEvent(rec.AssetName, rec.ReleaseTag, ev, ev.HLC); err != nil {
		return nil, err
	}
	if err := outbox.Delete(rec.Seq); err != nil {
		return nil, err
	}
	_ = os.Remove(rec.EncPath)
	return ev, nil
}

// ReplaceOutboxWithNoop replaces an un-uploaded outbox event seq with an empty
// GHM1 event (OpCount == 0) so SeqSet remains contiguous after discarding a
// retired-blob outbox event.
func (m *Manager) ReplaceOutboxWithNoop(ctx context.Context, seq uint64) error {
	lk, err := AcquireLock(m.StateDir)
	if err != nil {
		return err
	}
	defer lk.Release()

	outbox := m.Index.Outbox()
	list, err := outbox.List()
	if err != nil {
		return err
	}
	var target *OutboxRecord
	for i := range list {
		if list[i].Seq == seq {
			target = &list[i]
			break
		}
	}
	if target == nil {
		return nil
	}

	ev := &Event{
		DeviceID: m.DeviceID,
		Seq:      target.Seq,
		HLC:      target.HLC,
		Ops:      nil,
	}
	plain, err := EncodeEvent(ev)
	if err != nil {
		return err
	}
	enc, err := EncryptMetaBlob(m.Keyring, "meta", target.AssetName, plain)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(target.EncPath, enc); err != nil {
		return err
	}
	target.EncSize = int64(len(enc))
	target.LastError = ""
	if err := outbox.Delete(target.Seq); err != nil {
		return err
	}
	if err := outbox.Record(*target); err != nil {
		return err
	}
	fl := outboxFlusher{store: m.Store, keyring: m.Keyring, idx: m.Index, deviceID: m.DeviceID}
	_, err = fl.upload(ctx, *target)
	return err
}

// MarkOutboxUploadedRemote marks a pending outbox row as applied locally when
// store.Head confirms it was already uploaded remotely.
func (m *Manager) MarkOutboxUploadedRemote(rec OutboxRecord) error {
	data, err := os.ReadFile(rec.EncPath)
	if err != nil {
		return err
	}
	plain, err := DecryptMetaBlob(m.Keyring, "meta", rec.AssetName, data, MaxEventPlainBytes)
	if err != nil {
		return err
	}
	ev, err := DecodeEvent(plain)
	if err != nil {
		return err
	}
	if err := m.Index.ApplyEvent(rec.AssetName, rec.ReleaseTag, ev, ev.HLC); err != nil {
		return err
	}
	_ = os.Remove(rec.EncPath)
	return m.Index.Outbox().Delete(rec.Seq)
}
