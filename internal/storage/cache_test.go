package storage

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMetadataCacheLRUAndCoherency(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := newMetadataCache(2, 100, func() time.Time { return now })

	c.setVolume(VolumeInfo{Tag: "vol-1", ID: 1})
	c.setAssets("vol-1", []AssetInfo{{VolumeTag: "vol-1", Name: "a.enc", ID: 10, Size: 5}})
	c.setAssets("vol-2", []AssetInfo{{VolumeTag: "vol-2", Name: "b.enc", ID: 20, Size: 6}})

	// Touch vol-1 so vol-2 becomes LRU.
	if _, ok := c.getAsset("vol-1", "a.enc"); !ok {
		t.Fatal("expected vol-1/a.enc hit")
	}

	// Adding vol-3 must evict vol-2.
	c.setAssets("vol-3", []AssetInfo{{VolumeTag: "vol-3", Name: "c.enc", ID: 30, Size: 7}})
	if _, ok := c.getAsset("vol-2", "b.enc"); ok {
		t.Fatal("expected vol-2 to be evicted by LRU")
	}
	if _, ok := c.getAsset("vol-1", "a.enc"); !ok {
		t.Fatal("expected vol-1 to remain cached")
	}

	// Signed URL TTL expiry.
	c.setSignedURL("vol-1", "a.enc", "https://cdn.example/a?se="+now.Add(40*time.Second).Format(time.RFC3339))
	if _, ok := c.getSignedURL("vol-1", "a.enc"); !ok {
		t.Fatal("expected fresh signed URL hit")
	}
	now = now.Add(30 * time.Second) // past (40s - 15s skew) = 25s
	if _, ok := c.getSignedURL("vol-1", "a.enc"); ok {
		t.Fatal("expected expired signed URL miss")
	}
}

func TestSingleflightCoalescesConcurrentCalls(t *testing.T) {
	sf := newSingleflight()
	var runs atomic.Int32
	gate := make(chan struct{})

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := sf.Do("vol-1", func() (any, error) {
				runs.Add(1)
				<-gate
				return "ok", nil
			})
			if err != nil || v != "ok" {
				t.Errorf("unexpected result: v=%v err=%v", v, err)
			}
		}()
	}
	time.Sleep(15 * time.Millisecond)
	close(gate)
	wg.Wait()

	if got := runs.Load(); got != 1 {
		t.Fatalf("singleflight executed %d times, want 1", got)
	}
}
