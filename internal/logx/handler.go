package logx

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxValuerDepth = 8
	bufInitCap     = 256
	bufMaxPoolCap  = 64 * 1024
)

var bufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, bufInitCap))
	},
}

func getBuf() *bytes.Buffer {
	b := bufPool.Get().(*bytes.Buffer)
	b.Reset()
	return b
}

func putBuf(b *bytes.Buffer) {
	if b.Cap() > bufMaxPoolCap {
		return
	}
	bufPool.Put(b)
}

// SinkConfig configures one independent log destination.
type SinkConfig struct {
	Writer io.Writer  // Required (nil treated as io.Discard)
	Level  slog.Level // Per-sink threshold
	Format Format     // Per-sink format flags
	Color  bool       // ANSI level tinting (TTY text mode only; ignored for FormatJSON)
}

type writerHook struct {
	id uint64
	w  io.Writer
}

// Core holds shared mutable state across a root logger and all derived WithAttrs/WithGroup handlers.
type Core struct {
	minLevel atomic.Int64
	stateMu  sync.RWMutex
	writeMu  sync.Mutex

	primary  SinkConfig
	hooks    []writerHook
	nextHook uint64
	extra    []SinkConfig
	scrubber Scrubber
	closed   bool
}

// NewCore creates a shared Core with a primary sink (typically stderr) and optional extra sinks (--log-file).
func NewCore(primary SinkConfig, extra ...SinkConfig) *Core {
	if primary.Writer == nil {
		primary.Writer = io.Discard
	}
	extras := make([]SinkConfig, len(extra))
	for i, s := range extra {
		if s.Writer == nil {
			s.Writer = io.Discard
		}
		extras[i] = s
	}
	c := &Core{
		primary: primary,
		extra:   extras,
	}
	c.recomputeMinLevelLocked()
	return c
}

func (c *Core) recomputeMinLevelLocked() {
	min := c.primary.Level
	for _, s := range c.extra {
		if s.Level < min {
			min = s.Level
		}
	}
	c.minLevel.Store(int64(min))
}

// Logger returns the root *slog.Logger backed by an immutable Handler sharing this Core.
func (c *Core) Logger() *slog.Logger {
	return slog.New(&Handler{core: c})
}

// Discard returns a zero-overhead silent *slog.Logger for nil-logger defaults and tests.
func Discard() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

// SetPrimaryLevel updates the primary sink threshold atomically for all derived loggers.
func (c *Core) SetPrimaryLevel(l slog.Level) {
	c.stateMu.Lock()
	c.primary.Level = l
	c.recomputeMinLevelLocked()
	c.stateMu.Unlock()
}

// SetPrimaryFormat updates the primary sink format flags for all derived loggers.
func (c *Core) SetPrimaryFormat(f Format) {
	c.stateMu.Lock()
	c.primary.Format = f
	c.stateMu.Unlock()
}

// PushPrimaryWriter temporarily redirects ONLY the primary sink (e.g. live TTY progress bar).
// Extra sinks (--log-file) remain unaffected. Returned restore() is idempotent and order-independent.
// Contract: w.Write MUST NOT log back into c.
func (c *Core) PushPrimaryWriter(w io.Writer) (restore func()) {
	if w == nil {
		return func() {}
	}
	c.stateMu.Lock()
	c.nextHook++
	id := c.nextHook
	c.hooks = append(c.hooks, writerHook{id: id, w: w})
	c.stateMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			c.stateMu.Lock()
			for i := len(c.hooks) - 1; i >= 0; i-- {
				if c.hooks[i].id == id {
					c.hooks = append(c.hooks[:i], c.hooks[i+1:]...)
					break
				}
			}
			c.stateMu.Unlock()
		})
	}
}

// RegisterSecret registers a sensitive byte slice (copied internally, ignored if len < 8)
// for pre-serialization redaction (raw + URL-escaped forms). Wiped on Close().
func (c *Core) RegisterSecret(secret []byte) {
	c.scrubber.Register(secret)
}

// Close closes any owned io.Closer extra sinks and zeroes all registered secret buffers.
func (c *Core) Close() error {
	c.stateMu.Lock()
	if c.closed {
		c.stateMu.Unlock()
		return nil
	}
	c.closed = true
	extras := c.extra
	c.stateMu.Unlock()

	c.scrubber.Close()

	var firstErr error
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	for _, s := range extras {
		if cl, ok := s.Writer.(io.Closer); ok {
			if err := cl.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// Handler is an immutable slog.Handler sharing a single *Core across all derived children.
type Handler struct {
	core     *Core
	preAttrs []slog.Attr
	groups   []string
}

func (h *Handler) Enabled(_ context.Context, level slog.Level) bool {
	return int64(level) >= h.core.minLevel.Load()
}

func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	next := make([]slog.Attr, len(h.preAttrs)+len(attrs))
	copy(next, h.preAttrs)
	prefix := ""
	if len(h.groups) > 0 {
		prefix = strings.Join(h.groups, ".") + "."
	}
	for i, a := range attrs {
		if prefix != "" && a.Key != "" {
			a.Key = prefix + a.Key
		}
		next[len(h.preAttrs)+i] = a
	}
	return &Handler{
		core:     h.core,
		preAttrs: next,
		groups:   h.groups,
	}
}

func (h *Handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	next := make([]string, len(h.groups)+1)
	copy(next, h.groups)
	next[len(h.groups)] = name
	return &Handler{
		core:     h.core,
		preAttrs: h.preAttrs,
		groups:   next,
	}
}

type resolvedKV struct {
	key string
	val any // string, int64, uint64, float64, bool, nil
}

func (h *Handler) Handle(_ context.Context, r slog.Record) error {
	c := h.core

	// Snapshot active sink configs without holding locks during LogValuer resolution or encoding.
	c.stateMu.RLock()
	if c.closed {
		c.stateMu.RUnlock()
		return nil
	}
	primary := c.primary
	primaryW := primary.Writer
	if len(c.hooks) > 0 {
		primaryW = c.hooks[len(c.hooks)-1].w
	}
	primaryActive := r.Level >= primary.Level

	var activeExtras []SinkConfig
	for _, s := range c.extra {
		if r.Level >= s.Level {
			activeExtras = append(activeExtras, s)
		}
	}
	c.stateMu.RUnlock()

	if !primaryActive && len(activeExtras) == 0 {
		return nil
	}

	// Resolve message, caller frame (only if needed), and all attributes OUTSIDE all locks.
	msg := c.scrubber.ScrubString(r.Message)
	groupPrefix := ""
	if len(h.groups) > 0 {
		groupPrefix = strings.Join(h.groups, ".") + "."
	}
	var object string
	kvs := make([]resolvedKV, 0, len(h.preAttrs)+r.NumAttrs())
	appendPreAttr := func(a slog.Attr) {
		resolveAttr(&c.scrubber, "", a, 0, &object, &kvs)
	}
	appendAttr := func(a slog.Attr) {
		resolveAttr(&c.scrubber, groupPrefix, a, 0, &object, &kvs)
	}
	for _, a := range h.preAttrs {
		appendPreAttr(a)
	}
	r.Attrs(func(a slog.Attr) bool {
		appendAttr(a)
		return true
	})

	needShortFile := (primaryActive && primary.Format&FormatShortFile != 0)
	needLongFile := (primaryActive && primary.Format&FormatLongFile != 0)
	for _, s := range activeExtras {
		if s.Format&FormatShortFile != 0 {
			needShortFile = true
		}
		if s.Format&FormatLongFile != 0 {
			needLongFile = true
		}
	}
	var shortFile, longFile string
	if (needShortFile || needLongFile) && r.PC != 0 {
		frames := runtime.CallersFrames([]uintptr{r.PC})
		fr, _ := frames.Next()
		if fr.File != "" {
			if needLongFile {
				longFile = fmt.Sprintf("%s:%d", fr.File, fr.Line)
			}
			if needShortFile {
				shortFile = fmt.Sprintf("%s:%d", trimTwoSegments(fr.File), fr.Line)
			}
		}
	}

	// Format each sink line before acquiring writeMu.
	var primaryLine []byte
	var primaryBuf *bytes.Buffer
	if primaryActive {
		primaryBuf = getBuf()
		defer putBuf(primaryBuf)
		formatRecord(primaryBuf, primary.Format, primary.Color, r.Time, r.Level, msg, object, shortFile, longFile, kvs)
		primaryLine = primaryBuf.Bytes()
	}

	type extraWrite struct {
		w    io.Writer
		buf  *bytes.Buffer
		data []byte
	}
	var extraWrites []extraWrite
	for _, s := range activeExtras {
		b := getBuf()
		defer putBuf(b)
		formatRecord(b, s.Format, false, r.Time, r.Level, msg, object, shortFile, longFile, kvs)
		extraWrites = append(extraWrites, extraWrite{w: s.Writer, buf: b, data: b.Bytes()})
	}

	// Serialize complete line writes.
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	var firstErr error
	if primaryActive {
		if _, err := primaryW.Write(primaryLine); err != nil {
			firstErr = err
		}
	}
	for _, ew := range extraWrites {
		if _, err := ew.w.Write(ew.data); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func resolveAttr(sc *Scrubber, prefix string, a slog.Attr, depth int, object *string, kvs *[]resolvedKV) {
	if depth >= maxValuerDepth {
		if a.Key != "" {
			*kvs = append(*kvs, resolvedKV{key: prefix + a.Key, val: "[MAX_DEPTH]"})
		}
		return
	}
	v := a.Value
	if v.Kind() == slog.KindLogValuer {
		v = v.Resolve()
		resolveAttr(sc, prefix, slog.Attr{Key: a.Key, Value: v}, depth+1, object, kvs)
		return
	}
	if a.Equal(slog.Attr{}) {
		return
	}
	if v.Kind() == slog.KindGroup {
		gs := v.Group()
		if len(gs) == 0 {
			return
		}
		nextPrefix := prefix
		if a.Key != "" {
			nextPrefix = prefix + a.Key + "."
		}
		for _, ga := range gs {
			resolveAttr(sc, nextPrefix, ga, depth+1, object, kvs)
		}
		return
	}
	if a.Key == "" {
		return
	}
	if prefix == "" && a.Key == "object" {
		*object = sc.ScrubString(v.String())
		return
	}
	var rv any
	switch v.Kind() {
	case slog.KindString:
		rv = sc.ScrubString(v.String())
	case slog.KindInt64:
		rv = v.Int64()
	case slog.KindUint64:
		rv = v.Uint64()
	case slog.KindFloat64:
		rv = v.Float64()
	case slog.KindBool:
		rv = v.Bool()
	case slog.KindTime:
		rv = v.Time().UTC().Format(time.RFC3339Nano)
	case slog.KindDuration:
		rv = v.Duration().String()
	case slog.KindAny:
		switch x := v.Any().(type) {
		case nil:
			rv = nil
		case error:
			rv = sc.ScrubString(x.Error())
		case []byte:
			rv = sc.ScrubString(string(x))
		default:
			rv = sc.ScrubString(fmt.Sprint(x))
		}
	default:
		rv = sc.ScrubString(v.String())
	}
	*kvs = append(*kvs, resolvedKV{key: prefix + a.Key, val: rv})
}

func trimTwoSegments(file string) string {
	n := 0
	for i := len(file) - 1; i > 0; i-- {
		if file[i] == '/' || file[i] == '\\' {
			n++
			if n >= 2 {
				return file[i+1:]
			}
		}
	}
	return file
}

func formatRecord(buf *bytes.Buffer, f Format, color bool, t time.Time, level slog.Level, msg, object, shortFile, longFile string, kvs []resolvedKV) {
	if f&FormatJSON != 0 {
		formatJSONRecord(buf, f, t, level, msg, object, shortFile, longFile, kvs)
		return
	}
	formatTextRecord(buf, f, color, t, level, msg, object, shortFile, longFile, kvs)
}

func formatTextRecord(buf *bytes.Buffer, f Format, color bool, t time.Time, level slog.Level, msg, object, shortFile, longFile string, kvs []resolvedKV) {
	if f&(FormatDate|FormatTime|FormatMicroseconds) != 0 {
		if f&FormatUTC != 0 {
			t = t.UTC()
		}
		if f&FormatDate != 0 {
			y, m, d := t.Date()
			fmt.Fprintf(buf, "%04d/%02d/%02d ", y, m, d)
		}
		if f&(FormatTime|FormatMicroseconds) != 0 {
			hh, mm, ss := t.Clock()
			fmt.Fprintf(buf, "%02d:%02d:%02d", hh, mm, ss)
			if f&FormatMicroseconds != 0 {
				fmt.Fprintf(buf, ".%06d", t.Nanosecond()/1e3)
			}
			buf.WriteByte(' ')
		}
	}
	if f&FormatLongFile != 0 && longFile != "" {
		buf.WriteString(SanitizeDisplay(longFile))
		buf.WriteString(": ")
	} else if f&FormatShortFile != 0 && shortFile != "" {
		buf.WriteString(SanitizeDisplay(shortFile))
		buf.WriteString(": ")
	}
	if f&FormatPID != 0 {
		fmt.Fprintf(buf, "[%d] ", os.Getpid())
	}
	if f&FormatNoLevel == 0 {
		lvl := LevelString(level)
		if color {
			switch {
			case level >= LevelError:
				buf.WriteString("\x1b[31m")
			case level >= LevelWarn:
				buf.WriteString("\x1b[33m")
			case level >= LevelNotice:
				buf.WriteString("\x1b[32m")
			case level >= LevelInfo:
				buf.WriteString("\x1b[36m")
			default:
				buf.WriteString("\x1b[90m")
			}
		}
		fmt.Fprintf(buf, "%-6s", lvl)
		if color {
			buf.WriteString("\x1b[0m")
		}
		buf.WriteString(": ")
	}
	if object != "" {
		buf.WriteString(SanitizeDisplay(object))
		buf.WriteString(": ")
	}
	buf.WriteString(SanitizeDisplay(msg))
	for _, kv := range kvs {
		buf.WriteByte(' ')
		buf.WriteString(SanitizeDisplay(kv.key))
		buf.WriteByte('=')
		switch v := kv.val.(type) {
		case string:
			san := SanitizeDisplay(v)
			if strings.ContainsAny(san, " \t\r\n=\"") {
				buf.WriteString(strconv.Quote(san))
			} else {
				buf.WriteString(san)
			}
		case nil:
			buf.WriteString("null")
		default:
			fmt.Fprint(buf, v)
		}
	}
	buf.WriteByte('\n')
}

func formatJSONRecord(buf *bytes.Buffer, f Format, t time.Time, level slog.Level, msg, object, shortFile, longFile string, kvs []resolvedKV) {
	m := make(map[string]any, 6+len(kvs))
	m["time"] = t.UTC().Format(time.RFC3339Nano)
	m["level"] = LevelString(level)
	if f&FormatLongFile != 0 && longFile != "" {
		m["source"] = longFile
	} else if f&FormatShortFile != 0 && shortFile != "" {
		m["source"] = shortFile
	}
	if f&FormatPID != 0 {
		m["pid"] = os.Getpid()
	}
	if object != "" {
		m["object"] = object
	}
	m["msg"] = msg
	for _, kv := range kvs {
		m[kv.key] = kv.val
	}
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(m)
}

var _ slog.Handler = (*Handler)(nil)
