package engine

import (
	"os"
	"runtime"
	"strconv"
	"strings"
)

// DeviceProfile describes auto-tuned concurrency and memory limits derived
// from the current machine's CPU count and available RAM.
type DeviceProfile struct {
	CPUs          int
	AvailableRAM  int64 // 0 if unknown
	UploadWorkers int
	CheckWorkers  int
	MaxRAMBuffer  int64
}

// DetectDeviceProfile returns balanced, safe transfer defaults for the current
// device. Callers that pass explicit CLI flags always override these values.
func DetectDeviceProfile() DeviceProfile {
	return ComputeDeviceProfile(runtime.GOMAXPROCS(0), detectAvailableRAM())
}

// ComputeDeviceProfile is the pure, testable sizing formula for DeviceProfile.
func ComputeDeviceProfile(cpus int, availRAM int64) DeviceProfile {
	if cpus < 1 {
		cpus = 1
	}

	// Scale upload workers smoothly across phones (2-4) and desktops (4-8).
	uploadWorkers := cpus
	if uploadWorkers < 2 {
		uploadWorkers = 2
	}
	if uploadWorkers > 8 {
		uploadWorkers = 8
	}

	checkWorkers := cpus
	if checkWorkers < 2 {
		checkWorkers = 2
	}
	if checkWorkers > 8 {
		checkWorkers = 8
	}

	// Scale per-buffer RAM limit so 64 MiB packs stay in RAM on devices with
	// comfortable memory instead of spilling to flash/OTG storage.
	var maxRAM int64 = DefaultMaxRAMBuffer // 8 MiB safe floor
	switch {
	case availRAM >= 2*1024*1024*1024: // >= 2 GiB free
		maxRAM = 64 * 1024 * 1024
	case availRAM >= 1024*1024*1024: // >= 1 GiB free
		maxRAM = 32 * 1024 * 1024
	case availRAM >= 512*1024*1024: // >= 512 MiB free
		maxRAM = 16 * 1024 * 1024
	case availRAM > 0 && availRAM < 256*1024*1024:
		maxRAM = 4 * 1024 * 1024
		if uploadWorkers > 2 {
			uploadWorkers = 2
		}
	}

	return DeviceProfile{
		CPUs:          cpus,
		AvailableRAM:  availRAM,
		UploadWorkers: uploadWorkers,
		CheckWorkers:  checkWorkers,
		MaxRAMBuffer:  maxRAM,
	}
}

// detectAvailableRAM reads MemAvailable (falling back to MemFree) from
// /proc/meminfo on Linux/Android. Returns 0 when unavailable (e.g. Windows).
func detectAvailableRAM() int64 {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	return parseProcMemInfo(string(b))
}

func parseProcMemInfo(content string) int64 {
	var memFree int64
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(line, "MemAvailable:") {
			if n := parseMemInfoKiB(line); n > 0 {
				return n
			}
		} else if strings.HasPrefix(line, "MemFree:") {
			if n := parseMemInfoKiB(line); n > 0 {
				memFree = n
			}
		}
	}
	return memFree
}

func parseMemInfoKiB(line string) int64 {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0
	}
	kib, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || kib <= 0 {
		return 0
	}
	return kib * 1024
}
