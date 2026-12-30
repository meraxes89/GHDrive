package gui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

func parseRCParams(r *http.Request) (map[string]any, error) {
	params := make(map[string]any)
	for k, vals := range r.URL.Query() {
		if len(vals) > 0 {
			params[k] = vals[0]
		}
	}
	if r.Body == nil || r.ContentLength == 0 {
		return params, nil
	}
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") || ct == "" {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxRCBodyBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read request body: %w", err)
		}
		if len(body) > maxRCBodyBytes {
			return nil, errors.New("request body exceeds 1 MiB limit")
		}
		trimmed := strings.TrimSpace(string(body))
		if trimmed != "" {
			var decoded map[string]any
			if err := json.Unmarshal(body, &decoded); err != nil {
				return nil, fmt.Errorf("invalid JSON body: %w", err)
			}
			for k, v := range decoded {
				params[k] = v
			}
		}
	}
	return params, nil
}

func paramString(p map[string]any, key string) string {
	v, ok := p[key]
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	default:
		return fmt.Sprintf("%v", t)
	}
}

func paramBool(p map[string]any, key string) bool {
	v, ok := p[key]
	if !ok || v == nil {
		return false
	}
	switch t := v.(type) {
	case bool:
		return t
	case string:
		b, _ := strconv.ParseBool(t)
		return b
	default:
		return false
	}
}

func paramInt64(p map[string]any, key string) (int64, bool) {
	v, ok := p[key]
	if !ok || v == nil {
		return 0, false
	}
	switch t := v.(type) {
	case float64:
		return int64(t), true
	case int64:
		return t, true
	case int:
		return int64(t), true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		return n, err == nil
	default:
		return 0, false
	}
}

func writeRCJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeRCError(w http.ResponseWriter, status int, msg string) {
	writeRCJSON(w, status, map[string]any{
		"status": status,
		"error":  msg,
	})
}
