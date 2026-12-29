package engine

import "testing"

func TestComputeDeviceProfile(t *testing.T) {
	// Constrained low-RAM device (< 256 MiB free): caps workers at 2 and buffer at 4 MiB.
	low := ComputeDeviceProfile(8, 128*1024*1024)
	if low.UploadWorkers != 2 || low.MaxRAMBuffer != 4*1024*1024 {
		t.Fatalf("low-RAM profile unexpected: %+v", low)
	}

	// Typical modern phone (8 cores, 3 GiB free): 8 workers, 64 MiB buffer (packs stay in RAM).
	phone := ComputeDeviceProfile(8, 3*1024*1024*1024)
	if phone.UploadWorkers != 8 || phone.MaxRAMBuffer != 64*1024*1024 {
		t.Fatalf("phone profile unexpected: %+v", phone)
	}

	// Mid-range device (4 cores, 1.5 GiB free): 4 workers, 32 MiB buffer.
	mid := ComputeDeviceProfile(4, 1536*1024*1024)
	if mid.UploadWorkers != 4 || mid.MaxRAMBuffer != 32*1024*1024 {
		t.Fatalf("mid profile unexpected: %+v", mid)
	}

	// Unknown RAM (e.g. Windows): safe 8 MiB floor, minimum 2 workers.
	unknown := ComputeDeviceProfile(1, 0)
	if unknown.UploadWorkers != 2 || unknown.CheckWorkers != 2 || unknown.MaxRAMBuffer != DefaultMaxRAMBuffer {
		t.Fatalf("unknown RAM profile unexpected: %+v", unknown)
	}
}

func TestParseProcMemInfo(t *testing.T) {
	sample := "MemTotal:       8192000 kB\nMemFree:         512000 kB\nMemAvailable:   3145728 kB\n"
	if got := parseProcMemInfo(sample); got != 3145728*1024 {
		t.Fatalf("expected MemAvailable 3GiB, got %d", got)
	}
	fallback := "MemTotal:       4096000 kB\nMemFree:         262144 kB\n"
	if got := parseProcMemInfo(fallback); got != 262144*1024 {
		t.Fatalf("expected MemFree fallback 256MiB, got %d", got)
	}
}
