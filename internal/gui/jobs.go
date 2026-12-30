package gui

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/meraxes89/GHDrive/internal/progress"
)

const (
	DefaultMaxConcurrentJobs = 2
	DefaultMaxRetainedJobs   = 100
	DefaultMaxTransferred    = 500
)

// ErrTooManyJobs is returned when active concurrent jobs hit the configured cap.
var ErrTooManyJobs = errors.New("gui: maximum concurrent jobs reached")

// ErrJobNotFound is returned when a requested job ID is unknown or evicted.
var ErrJobNotFound = errors.New("gui: job not found")

// JobStatus matches rclone-web's /job/status response schema.
type JobStatus struct {
	ID        int64          `json:"id"`
	ExecuteID string         `json:"executeId"`
	Group     string         `json:"group"`
	Finished  bool           `json:"finished"`
	Success   bool           `json:"success"`
	Error     string         `json:"error"`
	Duration  float64        `json:"duration"`
	StartTime string         `json:"startTime"`
	EndTime   string         `json:"endTime"`
	Output    map[string]any `json:"output,omitempty"`
}

// TransferredItem matches rclone-web's /core/transferred item schema.
type TransferredItem struct {
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	Bytes       int64  `json:"bytes"`
	Group       string `json:"group"`
	CompletedAt string `json:"completed_at"`
	Error       string `json:"error,omitempty"`
	Checked     bool   `json:"checked,omitempty"`
}

// ActiveTransfer matches rclone-web's transferring/checking entry schema.
type ActiveTransfer struct {
	Name       string  `json:"name"`
	Size       int64   `json:"size"`
	Bytes      int64   `json:"bytes"`
	Percentage int     `json:"percentage"`
	Speed      float64 `json:"speed"`
	SpeedAvg   float64 `json:"speedAvg"`
	ETA        *int64  `json:"eta"`
	Group      string  `json:"group"`
}

// StatsResponse matches rclone-web's /core/stats response schema.
type StatsResponse struct {
	Bytes          int64            `json:"bytes"`
	TotalBytes     int64            `json:"totalBytes"`
	Speed          float64          `json:"speed"`
	ETA            *int64           `json:"eta"`
	Checks         int              `json:"checks"`
	TotalChecks    int              `json:"totalChecks"`
	Transfers      int              `json:"transfers"`
	TotalTransfers int              `json:"totalTransfers"`
	Errors         int              `json:"errors"`
	ElapsedTime    float64          `json:"elapsedTime"`
	Transferring   []ActiveTransfer `json:"transferring"`
	Checking       []string         `json:"checking"`
}

type jobRecord struct {
	id        int64
	group     string
	startTime time.Time
	endTime   time.Time
	finished  bool
	success   bool
	errMsg    string
	output    map[string]any
	cancel    context.CancelFunc
	tracker   *progress.StatsTracker
}

// JobManager tracks bounded background RC jobs, live progress snapshots, and
// a ring buffer of recently completed transfers.
type JobManager struct {
	mu            sync.Mutex
	nextID        int64
	maxConcurrent int
	maxRetained   int
	maxRing       int
	activeCount   int
	jobs          map[int64]*jobRecord
	order         []int64
	transferred   []TransferredItem
	bus           *EventBus
	wg            sync.WaitGroup
}

// SetEventBus attaches an EventBus so job lifecycle transitions publish EventJobUpdated.
func (jm *JobManager) SetEventBus(bus *EventBus) {
	jm.mu.Lock()
	jm.bus = bus
	jm.mu.Unlock()
}

// NewJobManager constructs a bounded JobManager.
func NewJobManager(maxConcurrent, maxRetained, maxRing int) *JobManager {
	if maxConcurrent <= 0 {
		maxConcurrent = DefaultMaxConcurrentJobs
	}
	if maxRetained <= 0 {
		maxRetained = DefaultMaxRetainedJobs
	}
	if maxRing <= 0 {
		maxRing = DefaultMaxTransferred
	}
	return &JobManager{
		maxConcurrent: maxConcurrent,
		maxRetained:   maxRetained,
		maxRing:       maxRing,
		jobs:          make(map[int64]*jobRecord),
	}
}

// Start launches fn asynchronously as a tracked job, returning its job ID.
func (jm *JobManager) Start(parentCtx context.Context, fn func(ctx context.Context, jobID int64, group string, reportProgress func(progress.Snapshot, []progress.ActiveItem)) (map[string]any, error)) (int64, error) {
	jm.mu.Lock()
	if jm.activeCount >= jm.maxConcurrent {
		jm.mu.Unlock()
		return 0, ErrTooManyJobs
	}
	jm.nextID++
	id := jm.nextID
	group := fmt.Sprintf("job/%d", id)
	ctx, cancel := context.WithCancel(parentCtx)
	now := time.Now().UTC()
	rec := &jobRecord{
		id:        id,
		group:     group,
		startTime: now,
		cancel:    cancel,
		tracker:   progress.NewStatsTracker(now),
	}
	jm.jobs[id] = rec
	jm.order = append(jm.order, id)
	jm.activeCount++
	jm.evictLocked()
	bus := jm.bus
	jm.wg.Add(1)
	jm.mu.Unlock()
	if bus != nil {
		bus.Publish(EventJobUpdated, map[string]any{"id": id, "group": group, "finished": false})
	}

	report := func(snap progress.Snapshot, items []progress.ActiveItem) {
		jm.mu.Lock()
		now := time.Now().UTC()
		rec.tracker.Update(snap, now)
		for _, it := range items {
			rec.tracker.SetItem(it, now)
		}
		jm.mu.Unlock()
	}

	go func() {
		defer jm.wg.Done()
		defer cancel()
		out, err := fn(ctx, id, group, report)
		jm.mu.Lock()
		rec.endTime = time.Now().UTC()
		rec.finished = true
		rec.output = out
		if err != nil {
			rec.success = false
			rec.errMsg = err.Error()
		} else {
			rec.success = true
		}
		if jm.activeCount > 0 {
			jm.activeCount--
		}
		doneBus := jm.bus
		success := rec.success
		errMsg := rec.errMsg
		jm.mu.Unlock()
		if doneBus != nil {
			doneBus.Publish(EventJobUpdated, map[string]any{"id": id, "group": group, "finished": true, "success": success, "error": errMsg})
		}
	}()

	return id, nil
}

// RecordTransferred appends a completed file transfer into the bounded ring buffer.
func (jm *JobManager) RecordTransferred(item TransferredItem) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if item.CompletedAt == "" {
		item.CompletedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	jm.transferred = append(jm.transferred, item)
	if len(jm.transferred) > jm.maxRing {
		drop := len(jm.transferred) - jm.maxRing
		jm.transferred = append([]TransferredItem(nil), jm.transferred[drop:]...)
	}
}

// Status returns the current JobStatus snapshot for id.
func (jm *JobManager) Status(id int64) (JobStatus, error) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	rec, ok := jm.jobs[id]
	if !ok {
		return JobStatus{}, ErrJobNotFound
	}
	end := rec.endTime
	if end.IsZero() {
		end = time.Now().UTC()
	}
	st := JobStatus{
		ID:        rec.id,
		Group:     rec.group,
		Finished:  rec.finished,
		Success:   rec.success,
		Error:     rec.errMsg,
		Duration:  end.Sub(rec.startTime).Seconds(),
		StartTime: rec.startTime.Format(time.RFC3339Nano),
		Output:    rec.output,
	}
	if rec.finished {
		st.EndTime = rec.endTime.Format(time.RFC3339Nano)
	}
	return st, nil
}

// Stop cancels a running job by ID.
func (jm *JobManager) Stop(id int64) error {
	jm.mu.Lock()
	rec, ok := jm.jobs[id]
	if !ok {
		jm.mu.Unlock()
		return ErrJobNotFound
	}
	cancel := rec.cancel
	jm.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

// CoreStats aggregates live progress across active jobs (or the most recent job).
func (jm *JobManager) CoreStats() StatsResponse {
	jm.mu.Lock()
	defer jm.mu.Unlock()

	resp := StatsResponse{
		Transferring: make([]ActiveTransfer, 0),
		Checking:     make([]string, 0),
	}
	now := time.Now().UTC()
	var earliest time.Time
	var etaSum float64
	var anyETA bool

	for _, rec := range jm.jobs {
		if rec.finished {
			continue
		}
		if earliest.IsZero() || rec.startTime.Before(earliest) {
			earliest = rec.startTime
		}
		snap := rec.tracker.Snapshot()
		resp.Bytes += snap.BytesDone
		resp.TotalBytes += snap.BytesTotal
		resp.Checks += snap.ChecksDone
		resp.TotalChecks += snap.ChecksTotal
		resp.Transfers += snap.FilesDone
		resp.TotalTransfers += snap.FilesTotal
		resp.Errors += snap.ErrorsCount
		spd := rec.tracker.SpeedBPS()
		resp.Speed += spd
		if eta, ok := rec.tracker.ETA(); ok {
			if !anyETA || eta.Seconds() > etaSum {
				etaSum = eta.Seconds()
				anyETA = true
			}
		}
		for _, it := range rec.tracker.SortedActiveItems() {
			if snap.Phase == "check" {
				resp.Checking = append(resp.Checking, it.Label)
				continue
			}
			pct := 0
			if it.BytesTotal > 0 {
				pct = int((it.BytesDone * 100) / it.BytesTotal)
				if pct > 100 {
					pct = 100
				}
			}
			var itemETA *int64
			if it.ETAKnown {
				v := int64(it.ETA.Seconds())
				itemETA = &v
			}
			resp.Transferring = append(resp.Transferring, ActiveTransfer{
				Name:       it.Label,
				Size:       it.BytesTotal,
				Bytes:      it.BytesDone,
				Percentage: pct,
				Speed:      it.RateBPS,
				SpeedAvg:   it.RateBPS,
				ETA:        itemETA,
				Group:      rec.group,
			})
		}
	}
	if !earliest.IsZero() {
		resp.ElapsedTime = now.Sub(earliest).Seconds()
	}
	if anyETA {
		v := int64(etaSum)
		resp.ETA = &v
	}
	return resp
}

// Transferred returns a copy of the bounded transferred-items ring buffer.
func (jm *JobManager) Transferred() []TransferredItem {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	out := make([]TransferredItem, len(jm.transferred))
	copy(out, jm.transferred)
	return out
}

// CancelAllAndWait cancels all running jobs and waits for them to exit.
func (jm *JobManager) CancelAllAndWait() {
	jm.mu.Lock()
	for _, rec := range jm.jobs {
		if !rec.finished && rec.cancel != nil {
			rec.cancel()
		}
	}
	jm.mu.Unlock()
	jm.wg.Wait()
}

func (jm *JobManager) evictLocked() {
	for len(jm.order) > jm.maxRetained {
		oldestID := jm.order[0]
		rec, ok := jm.jobs[oldestID]
		if ok && !rec.finished {
			break
		}
		delete(jm.jobs, oldestID)
		jm.order = jm.order[1:]
	}
}
