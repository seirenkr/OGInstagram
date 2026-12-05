package main

import (
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func shortcodePK(shortcode string) *big.Int {
	raw, err := base64.RawURLEncoding.DecodeString(strings.Repeat("A", (4-len(shortcode)%4)%4) + shortcode)
	if err != nil {
		return nil
	}
	return new(big.Int).SetBytes(raw)
}

func validPostShortcode(shortcode string) bool {
	pk := shortcodePK(shortcode)
	return validShortcode(shortcode) && pk != nil && pk.IsInt64()
}

func pkShortcode(pk uint64) string {
	const digits = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	var out [11]byte
	i := len(out)
	for {
		i--
		out[i] = digits[pk%64]
		if pk /= 64; pk == 0 {
			return string(out[i:])
		}
	}
}

const igEpochMs = 1314220021721

func shortcodeTime(shortcode string) time.Time {
	pk := shortcodePK(shortcode)
	if pk == nil || pk.Sign() == 0 || !pk.IsInt64() {
		return time.Time{}
	}
	t := time.UnixMilli((pk.Int64() >> 23) + igEpochMs).UTC()
	if t.After(time.Now()) {
		return time.Time{}
	}
	return t
}

func (a *App) postAvatarURL(baseURL string, post Post) string {
	if post.ProfilePic == "" {
		return baseURL + defaultAvatarPath
	}
	return a.offloadSigner.url(baseURL, "/offload/"+url.PathEscape(post.Shortcode)+"/avatar", false)
}

func (a *App) profileAvatarURL(baseURL string, p Profile) string {
	if p.ProfilePic == "" {
		return baseURL + defaultAvatarPath
	}
	path := "/offload/@" + url.PathEscape(strings.ToLower(p.Username)) + "/avatar"
	return a.offloadSigner.url(baseURL, path, false)
}

func (a *App) profileMediaOffloadURL(baseURL, username string, index int) string {
	path := "/offload/@" + url.PathEscape(strings.ToLower(username)) + "/" + strconv.Itoa(index+1)
	return a.offloadSigner.url(baseURL, path, false)
}

func jsonBytes(v any) []byte {
	b, _ := json.Marshal(v)
	return append(b, '\n')
}

func normalizeCDNHost(raw string) string {
	if raw == "" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	if strings.HasSuffix(u.Hostname(), ".fbcdn.net") || strings.HasSuffix(u.Hostname(), ".cdninstagram.com") {
		u.Host = "scontent.cdninstagram.com"
		return u.String()
	}
	return raw
}

func fmtCount(value int) string {
	if value < 0 {
		value = 0
	}
	s := strconv.Itoa(value)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func statsLine(prefix string, likes, comments int) string {
	line := prefix
	if likes >= 0 {
		line += "❤️ " + fmtCount(likes) + "  "
	}
	if comments >= 0 {
		line += "\U0001f4ac " + fmtCount(comments) + "  "
	}
	return strings.TrimSuffix(line, "  ")
}

func truncateFlat(text string, limit int) string {
	var lines []string
	for _, l := range strings.Split(text, "\n") {
		if t := strings.TrimSpace(l); t != "" {
			lines = append(lines, t)
		}
	}
	flat := strings.Join(lines, " ")

	r := []rune(flat)
	if len(r) <= limit {
		return flat
	}
	return strings.TrimRight(string(r[:limit-3]), " \t\n") + "..."
}

func normalizeCaption(text string) string {
	lines := strings.Split(text, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return strings.Trim(strings.Join(lines, "\n"), "\n")
}

func postDescription(caption, reaction string) string {
	nc := normalizeCaption(caption)
	tr := strings.TrimSpace(reaction)
	if tr != "" && nc != "" {
		return tr + "\n\n" + nc
	}
	if tr != "" {
		return tr
	}
	return nc
}

func isoTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

const (
	cdnFallbackTTL = 24 * time.Hour
	cdnTTLMargin   = 30 * time.Minute
	cdnReuseMax    = 7 * 24 * time.Hour
)

func cdnExpiry(rawURL string) (time.Time, bool) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return time.Time{}, false
	}
	n, err := strconv.ParseInt(u.Query().Get("oe"), 16, 64)
	if err != nil || n <= 0 {
		return time.Time{}, false
	}
	return time.Unix(n, 0), true
}

func cacheTTLFromURLs(urls ...string) time.Duration {
	ttl := cdnFallbackTTL
	for _, u := range urls {
		if expiry, ok := cdnExpiry(u); ok {
			ttl = min(ttl, max(time.Until(expiry)-cdnTTLMargin, time.Minute))
		}
	}
	return ttl
}

func reuseTTLFromURLs(urls ...string) time.Duration {
	ttl := cacheTTLFromURLs(urls...)
	for _, u := range urls {
		if expiry, ok := cdnExpiry(u); ok {
			ttl = max(ttl, time.Until(expiry)-cdnTTLMargin)
		}
	}
	return min(ttl, cdnReuseMax)
}

func liveURL(rawURL string, storedAt time.Time) bool {
	if expiry, ok := cdnExpiry(rawURL); ok {
		return time.Until(expiry) > cdnTTLMargin || time.Since(storedAt) < time.Minute
	}
	return time.Since(storedAt) < cdnFallbackTTL
}

func mediaIndexFor(post Post, requested int) int {
	return max(0, min(requested, len(post.Attachments)-1))
}

func instagramPostURL(postType, shortcode string, mediaIndex int, specified bool) string {
	target := instagramOrigin + "/" + normalizePostType(postType) + "/" + url.PathEscape(shortcode) + "/"
	if specified {
		target += "?img_index=" + strconv.Itoa(mediaIndex+1)
	}
	return target
}

func (a *App) offloadURL(baseURL, shortcode string, index int, thumbnail bool) string {
	path := "/offload/" + url.PathEscape(shortcode) + "/" + strconv.Itoa(index+1)
	return a.offloadSigner.url(baseURL, path, thumbnail)
}

func videoDisplaySize(att Attachment) (int, int) {
	m := 1.0
	if att.Kind == "video" {
		if att.Width > 1920 || att.Height > 1920 {
			m = 0.5
		}
		if att.Width < 400 && att.Height < 400 {
			m = 2
		}
	}
	return int(float64(att.Width)*m + 0.5), int(float64(att.Height)*m + 0.5)
}

const galleryEmoji = "🖼️"

const activityMaxImages = 4

type attachmentSelection struct {
	items     []selectedAttachment
	indicator string
}

type selectedAttachment struct {
	att   Attachment
	index int
}

func selectActivityAttachments(post Post, mediaIndex int, specified bool) attachmentSelection {
	total := len(post.Attachments)
	if specified || total <= 1 {
		sel := mediaIndexFor(post, mediaIndex)
		s := attachmentSelection{items: []selectedAttachment{{post.Attachments[sel], sel}}}
		if total > 1 {
			s.indicator = galleryEmoji + " " + strconv.Itoa(sel+1) + " / " + strconv.Itoa(total)
		}
		return s
	}
	if post.Attachments[0].Kind == "video" {
		return attachmentSelection{
			items:     []selectedAttachment{{post.Attachments[0], 0}},
			indicator: galleryEmoji + " 1 / " + strconv.Itoa(total),
		}
	}
	var images []selectedAttachment
	for i, att := range post.Attachments {
		if att.Kind == "image" {
			images = append(images, selectedAttachment{att, i})
			if len(images) >= activityMaxImages {
				break
			}
		}
	}

	return attachmentSelection{items: images, indicator: galleryEmoji + " " + strconv.Itoa(total)}
}

func withIndicator(indicator, statsLine string) string {
	if indicator != "" && statsLine != "" {
		return indicator + "  " + statsLine
	}
	return indicator + statsLine
}
