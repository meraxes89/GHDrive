package storage

import (
	"container/list"
	"net/url"
	"strconv"
	"sync"
	"time"
)

const (
	defaultMaxCachedVolumes = 64
	defaultMaxCachedAssets  = 64 * 1024
	defaultSignedURLTTL     = 30 * time.Second
	minSignedURLTTL         = 5 * time.Second
	maxSignedURLTTL         = 45 * time.Second
	signedURLSkewMargin     = 15 * time.Second
)

type signedURLEntry struct {
	rawURL    string
	expiresAt time.Time
}

type volAssetsEntry struct {
	tag    string
	assets map[string]AssetInfo
	elem   *list.Element
}

// metadataCache is a bounded LRU cache for volume metadata, per-volume asset
// maps, and short-lived pre-signed CDN URLs.
type metadataCache struct {
	mu           sync.Mutex
	maxVolumes   int
	maxAssets    int
	totalAssets  int
	volumes      map[string]VolumeInfo
	assetMaps    map[string]*volAssetsEntry
	lruOrder     *list.List // front = most recently used
	signedURLs   map[string]signedURLEntry
	nowFunc      func() time.Time
}

func newMetadataCache(maxVolumes, maxAssets int, nowFunc func() time.Time) *metadataCache {
	if maxVolumes <= 0 {
		maxVolumes = defaultMaxCachedVolumes
	}
	if maxAssets <= 0 {
		maxAssets = defaultMaxCachedAssets
	}
	if nowFunc == nil {
		nowFunc = time.Now
	}
	return &metadataCache{
		maxVolumes: maxVolumes,
		maxAssets:  maxAssets,
		volumes:    make(map[string]VolumeInfo),
		assetMaps:  make(map[string]*volAssetsEntry),
		lruOrder:   list.New(),
		signedURLs: make(map[string]signedURLEntry),
		nowFunc:    nowFunc,
	}
}

func (c *metadataCache) getVolume(tag string) (VolumeInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.volumes[tag]
	return v, ok
}

func (c *metadataCache) setVolume(v VolumeInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.volumes[v.Tag] = v
}

func (c *metadataCache) getAssets(tag string) ([]AssetInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.assetMaps[tag]
	if !ok {
		return nil, false
	}
	c.lruOrder.MoveToFront(entry.elem)
	out := make([]AssetInfo, 0, len(entry.assets))
	for _, a := range entry.assets {
		out = append(out, a)
	}
	return out, true
}

func (c *metadataCache) getAsset(tag, name string) (AssetInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.assetMaps[tag]
	if !ok {
		return AssetInfo{}, false
	}
	c.lruOrder.MoveToFront(entry.elem)
	a, ok := entry.assets[name]
	return a, ok
}

func (c *metadataCache) setAssets(tag string, assets []AssetInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if old, ok := c.assetMaps[tag]; ok {
		c.totalAssets -= len(old.assets)
		c.lruOrder.Remove(old.elem)
		delete(c.assetMaps, tag)
	}

	m := make(map[string]AssetInfo, len(assets))
	for _, a := range assets {
		m[a.Name] = a
	}
	entry := &volAssetsEntry{
		tag:    tag,
		assets: m,
	}
	entry.elem = c.lruOrder.PushFront(entry)
	c.assetMaps[tag] = entry
	c.totalAssets += len(m)

	if v, ok := c.volumes[tag]; ok {
		v.AssetCount = len(m)
		c.volumes[tag] = v
	}
	c.evictLocked()
}

func (c *metadataCache) putAsset(a AssetInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if entry, ok := c.assetMaps[a.VolumeTag]; ok {
		if _, existed := entry.assets[a.Name]; !existed {
			c.totalAssets++
		}
		entry.assets[a.Name] = a
		c.lruOrder.MoveToFront(entry.elem)
		c.evictLocked()
	}
	if v, ok := c.volumes[a.VolumeTag]; ok {
		if entry, exists := c.assetMaps[a.VolumeTag]; exists {
			v.AssetCount = len(entry.assets)
		} else {
			v.AssetCount++
		}
		c.volumes[a.VolumeTag] = v
	}
	delete(c.signedURLs, signedURLKey(a.VolumeTag, a.Name))
}

func (c *metadataCache) deleteAsset(tag, name string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if entry, ok := c.assetMaps[tag]; ok {
		if _, existed := entry.assets[name]; existed {
			delete(entry.assets, name)
			c.totalAssets--
		}
	}
	if v, ok := c.volumes[tag]; ok && v.AssetCount > 0 {
		if entry, exists := c.assetMaps[tag]; exists {
			v.AssetCount = len(entry.assets)
		} else {
			v.AssetCount--
		}
		c.volumes[tag] = v
	}
	delete(c.signedURLs, signedURLKey(tag, name))
}

func (c *metadataCache) evictVolume(tag string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	delete(c.volumes, tag)
	if entry, ok := c.assetMaps[tag]; ok {
		c.totalAssets -= len(entry.assets)
		c.lruOrder.Remove(entry.elem)
		delete(c.assetMaps, tag)
	}
	prefix := tag + "\x00"
	for k := range c.signedURLs {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			delete(c.signedURLs, k)
		}
	}
}

func (c *metadataCache) getSignedURL(tag, name string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := signedURLKey(tag, name)
	entry, ok := c.signedURLs[k]
	if !ok {
		return "", false
	}
	if !c.nowFunc().Before(entry.expiresAt) {
		delete(c.signedURLs, k)
		return "", false
	}
	return entry.rawURL, true
}

func (c *metadataCache) setSignedURL(tag, name, rawURL string) {
	ttl := parseSignedURLTTL(rawURL, c.nowFunc())
	c.mu.Lock()
	defer c.mu.Unlock()
	c.signedURLs[signedURLKey(tag, name)] = signedURLEntry{
		rawURL:    rawURL,
		expiresAt: c.nowFunc().Add(ttl),
	}
}

func (c *metadataCache) evictSignedURL(tag, name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.signedURLs, signedURLKey(tag, name))
}

func (c *metadataCache) evictLocked() {
	for len(c.assetMaps) > c.maxVolumes || c.totalAssets > c.maxAssets {
		back := c.lruOrder.Back()
		if back == nil {
			break
		}
		entry := back.Value.(*volAssetsEntry)
		c.totalAssets -= len(entry.assets)
		c.lruOrder.Remove(back)
		delete(c.assetMaps, entry.tag)
	}
}

func signedURLKey(tag, name string) string {
	return tag + "\x00" + name
}

// parseSignedURLTTL parses Azure SAS `se=` (RFC3339) or unix `exp=` query
// parameters, subtracts a 15s skew margin, and clamps to [5s, 45s].
func parseSignedURLTTL(rawURL string, now time.Time) time.Duration {
	u, err := url.Parse(rawURL)
	if err != nil {
		return defaultSignedURLTTL
	}
	q := u.Query()
	var ttl time.Duration
	if se := q.Get("se"); se != "" {
		if ts, err := time.Parse(time.RFC3339, se); err == nil {
			ttl = ts.Sub(now) - signedURLSkewMargin
		}
	} else if exp := q.Get("exp"); exp != "" {
		if unix, err := strconv.ParseInt(exp, 10, 64); err == nil {
			ttl = time.Unix(unix, 0).Sub(now) - signedURLSkewMargin
		}
	} else {
		return defaultSignedURLTTL
	}
	if ttl < minSignedURLTTL {
		return minSignedURLTTL
	}
	if ttl > maxSignedURLTTL {
		return maxSignedURLTTL
	}
	return ttl
}

// singleflight deduplicates concurrent in-flight lookups by key (stdlib only).
type singleflight struct {
	mu    sync.Mutex
	calls map[string]*sfCall
}

type sfCall struct {
	wg  sync.WaitGroup
	val any
	err error
}

func newSingleflight() *singleflight {
	return &singleflight{calls: make(map[string]*sfCall)}
}

func (sf *singleflight) Do(key string, fn func() (any, error)) (any, error) {
	sf.mu.Lock()
	if c, ok := sf.calls[key]; ok {
		sf.mu.Unlock()
		c.wg.Wait()
		return c.val, c.err
	}
	c := &sfCall{}
	c.wg.Add(1)
	sf.calls[key] = c
	sf.mu.Unlock()

	c.val, c.err = fn()
	c.wg.Done()

	sf.mu.Lock()
	delete(sf.calls, key)
	sf.mu.Unlock()

	return c.val, c.err
}
