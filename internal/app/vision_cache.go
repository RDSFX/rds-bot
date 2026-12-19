package app

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
)

const maxMemoryVisionCache = 512

var fallbackVisionCache = struct {
	mu    sync.Mutex
	order []string
	items map[string]string
}{
	items: make(map[string]string),
}

func describeImagesForLog(images []string) (string, int) {
	mimes := make([]string, 0, len(images))
	totalBytes := 0
	for _, img := range images {
		if strings.HasPrefix(img, "data:") {
			header, raw, ok := strings.Cut(img, ",")
			mime := strings.TrimPrefix(header, "data:")
			if semi := strings.IndexByte(mime, ';'); semi >= 0 {
				mime = mime[:semi]
			}
			if mime == "" {
				mime = "data"
			}
			mimes = append(mimes, mime)
			if ok {
				totalBytes += base64.StdEncoding.DecodedLen(len(raw))
			}
		} else {
			mimes = append(mimes, "url")
		}
	}
	return strings.Join(mimes, ","), totalBytes
}

func buildVisionCacheKey(vp Preset, sysPrompt, question string, images []string) string {
	h := sha256.New()
	h.Write([]byte(vp.Provider))
	h.Write([]byte{0})
	h.Write([]byte(vp.Model))
	h.Write([]byte{0})
	h.Write([]byte(sysPrompt))
	h.Write([]byte{0})
	h.Write([]byte(question))
	for _, img := range images {
		h.Write([]byte{0})
		h.Write([]byte(img))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func getVisionCacheMemory(key string) (string, bool) {
	fallbackVisionCache.mu.Lock()
	defer fallbackVisionCache.mu.Unlock()
	desc, ok := fallbackVisionCache.items[key]
	return desc, ok && desc != ""
}

func setVisionCacheMemory(key, desc string) {
	if key == "" || desc == "" {
		return
	}
	fallbackVisionCache.mu.Lock()
	defer fallbackVisionCache.mu.Unlock()
	if _, exists := fallbackVisionCache.items[key]; !exists {
		if len(fallbackVisionCache.order) >= maxMemoryVisionCache {
			oldest := fallbackVisionCache.order[0]
			fallbackVisionCache.order = fallbackVisionCache.order[1:]
			delete(fallbackVisionCache.items, oldest)
		}
		fallbackVisionCache.order = append(fallbackVisionCache.order, key)
	}
	fallbackVisionCache.items[key] = desc
}

func cachedVisionComplete(ctx context.Context, store *Store, model ModelClient, vp Preset, sysPrompt, question string, images []string) (string, bool, error) {
	key := buildVisionCacheKey(vp, sysPrompt, question, images)
	if store != nil {
		if desc, ok := store.GetVisionCache(ctx, key); ok {
			return desc, true, nil
		}
	} else if desc, ok := getVisionCacheMemory(key); ok {
		return desc, true, nil
	}
	var msgs []Message
	if trimmed := strings.TrimSpace(sysPrompt); trimmed != "" {
		msgs = append(msgs, Message{Role: "system", Content: trimmed})
	}
	msgs = append(msgs, userMessage(Incoming{Text: question, Images: images}))
	reply, err := model.Complete(ctx, vp, msgs, nil)
	if err != nil {
		return "", false, err
	}
	text, ok := reply.Content.(string)
	text = strings.TrimSpace(text)
	if !ok || text == "" {
		return "", false, fmt.Errorf("图片解读没有返回文字")
	}
	if store != nil {
		store.SetVisionCache(ctx, key, text)
	} else {
		setVisionCacheMemory(key, text)
	}
	return text, false, nil
}
