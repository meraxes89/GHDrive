package engine

import (
	"context"
	"errors"
	"testing"
)

func TestTransferBudget_CautiousAtomicAndHardCancel(t *testing.T) {
	b := NewTransferBudget(100, CutoffCautious, nil)
	r1, ok := b.TryReserve(60)
	if !ok {
		t.Fatal("expected first reservation ok")
	}
	if _, ok := b.TryReserve(50); ok {
		t.Fatal("expected second reservation exceeding limit to fail")
	}
	r1.Release()
	if _, ok := b.TryReserve(80); !ok {
		t.Fatal("expected reservation ok after release")
	}

	b.MarkSkippedOversize()
	if !b.Tripped() || b.SkippedOversize() != 1 {
		t.Fatalf("expected tripped=true skipped=1, got tripped=%v skipped=%d", b.Tripped(), b.SkippedOversize())
	}

	// Hard mode cancels child context and returns ErrMaxTransferReached.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bh := NewTransferBudget(50, CutoffHard, cancel)
	if err := bh.AddWire(60); !errors.Is(err, ErrMaxTransferReached) {
		t.Fatalf("expected ErrMaxTransferReached, got %v", err)
	}
	if ctx.Err() == nil {
		t.Fatal("expected hard budget to cancel ctx")
	}
}

func TestOrderBy_ParseAndSort(t *testing.T) {
	ob, err := ParseOrderBy("size,desc")
	if err != nil || ob.Field != OrderSize || !ob.Desc {
		t.Fatalf("unexpected parse: %+v err=%v", ob, err)
	}
	if _, err := ParseOrderBy("bogus,asc"); err == nil {
		t.Fatal("expected error for invalid field")
	}
	if _, err := ParseOrderBy("size,sideways"); err == nil {
		t.Fatal("expected error for invalid direction")
	}

	files := []ScannedFile{
		{LogicalPath: "b.bin", Size: 10},
		{LogicalPath: "a.bin", Size: 30},
		{LogicalPath: "c.bin", Size: 10},
	}
	sortScannedFiles(files, ob)
	if files[0].LogicalPath != "a.bin" || files[1].LogicalPath != "b.bin" || files[2].LogicalPath != "c.bin" {
		t.Fatalf("unexpected sort order: %+v", files)
	}
}
