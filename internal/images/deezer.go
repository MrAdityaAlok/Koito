package images

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/gabehf/koito/internal/cfg"
	"github.com/gabehf/koito/internal/logger"
	"github.com/gabehf/koito/internal/utils"
	"github.com/gabehf/koito/queue"
	"github.com/rs/zerolog"
	"golang.org/x/text/unicode/norm"
)

const (
	deezerBaseUrl       = "https://api.deezer.com"
	albumImageEndpoint  = "/search/album?q=%s"
	artistImageEndpoint = "/search/artist?q=%s"

	// MD5 of empty string; Deezer CDN uses this hash when no real image exists.
	deezerPlaceholderHash    = "d41d8cd98f00b204e9800998ecf8427e"
	defaultRateLimitCooldown = 60 * time.Second
	minRateLimitCooldown     = 10 * time.Second
	maxRateLimitCooldown     = 10 * time.Minute
	maxLoggedBodyBytes       = 8 * 1024
	maxResponseBodyBytes     = 2 << 20 // 2 MiB
	maxAlternateAliases      = 3
)

type DeezerClient struct {
	url           string
	authHeader    string
	userAgent     string
	requestQueue  *queue.RequestQueue
	cooldownUntil atomic.Int64 // unix nanos; global cooldown on quota/429 errors
	now           func() time.Time
}

type DeezerAPIError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Code    int    `json:"code"`
}

type deezerEnvelope interface {
	apiError() *DeezerAPIError
}

type DeezerAlbumResponse struct {
	Data  []DeezerAlbum   `json:"data"`
	Error *DeezerAPIError `json:"error,omitempty"`
}

func (r *DeezerAlbumResponse) apiError() *DeezerAPIError { return r.Error }

type DeezerAlbum struct {
	Title    string            `json:"title"`
	Artist   DeezerAlbumArtist `json:"artist"`
	CoverXL  string            `json:"cover_xl"`
	CoverBig string            `json:"cover_big"`
	CoverMd  string            `json:"cover_medium"`
	CoverSm  string            `json:"cover_small"`
}

type DeezerAlbumArtist struct {
	Name string `json:"name"`
}

type DeezerArtistResponse struct {
	Data  []DeezerArtist  `json:"data"`
	Error *DeezerAPIError `json:"error,omitempty"`
}

func (r *DeezerArtistResponse) apiError() *DeezerAPIError { return r.Error }

type DeezerArtist struct {
	Name       string `json:"name"`
	PictureXL  string `json:"picture_xl"`
	PictureBig string `json:"picture_big"`
	PictureMd  string `json:"picture_medium"`
	PictureSm  string `json:"picture_small"`
}

func NewDeezerClient() *DeezerClient {
	ret := &DeezerClient{
		url:          deezerBaseUrl,
		userAgent:    cfg.UserAgent(),
		requestQueue: queue.NewRequestQueue(2, 2),
		now:          time.Now,
	}
	if customUrl := cfg.DeezerApiUrl(); customUrl != "" {
		ret.url = customUrl
		if apiKey := cfg.DeezerApiKey(); apiKey != "" {
			ret.authHeader = "Bearer " + apiKey
		}
	}
	return ret
}

func (c *DeezerClient) Shutdown() {
	c.requestQueue.Shutdown()
}

func (c *DeezerClient) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *DeezerClient) inCooldown() bool {
	until := c.cooldownUntil.Load()
	return until > 0 && c.currentTime().UnixNano() < until
}

func (c *DeezerClient) setCooldown(d time.Duration) {
	if d <= 0 {
		d = defaultRateLimitCooldown
	}
	target := c.currentTime().Add(d).UnixNano()
	for {
		cur := c.cooldownUntil.Load()
		if cur >= target || c.cooldownUntil.CompareAndSwap(cur, target) {
			return
		}
	}
}

func (c *DeezerClient) doRequest(ctx context.Context, req *http.Request) (int, []byte, http.Header, error) {
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "application/json")
	if c.authHeader != "" {
		req.Header.Set("Authorization", c.authHeader)
	}

	var status int
	var headers http.Header
	resultChan := c.requestQueue.Enqueue(ctx, func(client *http.Client, done chan<- queue.RequestResult) {
		resp, err := client.Do(req)
		if err != nil {
			done <- queue.RequestResult{Err: err}
			return
		}
		defer resp.Body.Close()
		status = resp.StatusCode
		headers = resp.Header.Clone()
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
		done <- queue.RequestResult{Body: body, Err: err}
	})

	select {
	case <-ctx.Done():
		return 0, nil, nil, ctx.Err()
	case result := <-resultChan:
		return status, result.Body, headers, result.Err
	}
}

func (c *DeezerClient) getEntity(ctx context.Context, endpoint string, result deezerEnvelope) error {
	l := logger.FromContext(ctx)
	if c.inCooldown() {
		l.Debug().Str("endpoint", endpoint).Msg("Deezer: skipping request during rate-limit cooldown")
		return fmt.Errorf("deezer cooldown active: %w", ErrRateLimited)
	}

	fullURL := c.url + endpoint
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return fmt.Errorf("getEntity: %w", err)
	}

	start := c.currentTime()
	status, body, headers, err := c.doRequest(ctx, req)
	elapsedMs := c.currentTime().Sub(start).Milliseconds()
	if err != nil {
		l.Warn().Err(err).Str("url", fullURL).Int64("elapsed_ms", elapsedMs).Msg("Deezer request failed")
		return fmt.Errorf("getEntity: %w", err)
	}

	l.Debug().
		Str("method", http.MethodGet).
		Str("url", fullURL).
		Int("status", status).
		Int64("elapsed_ms", elapsedMs).
		Str("body", truncateForLog(body)).
		Msg("Deezer response")

	if status == http.StatusTooManyRequests {
		c.setCooldown(parseRetryAfter(headers.Get("Retry-After"), c.currentTime()))
		l.Warn().Int("status", status).Str("url", fullURL).Msg("Deezer rate limited")
		return fmt.Errorf("deezer HTTP %d: %w", status, ErrRateLimited)
	}
	if status == http.StatusNotFound {
		return fmt.Errorf("deezer HTTP 404: %w", ErrNotFound)
	}
	if status < 200 || status >= 300 {
		l.Warn().Int("status", status).Str("url", fullURL).Msg("Deezer non-OK response")
		return fmt.Errorf("received non-ok status from Deezer: %d", status)
	}

	if err := json.Unmarshal(body, result); err != nil {
		l.Warn().Err(err).Str("url", fullURL).Msg("Failed to unmarshal Deezer response")
		return fmt.Errorf("getEntity: decode: %w", err)
	}

	if apiErr := result.apiError(); apiErr != nil {
		classified := c.classifyAPIError(apiErr)
		l.Warn().Int("code", apiErr.Code).Str("type", apiErr.Type).Str("message", apiErr.Message).Str("url", fullURL).Msg("Deezer API error")
		return classified
	}
	return nil
}

func (c *DeezerClient) classifyAPIError(apiErr *DeezerAPIError) error {
	switch apiErr.Code {
	case 4, 700:
		// 4 = Quota limit exceeded, 700 = Service busy
		c.setCooldown(defaultRateLimitCooldown)
		return fmt.Errorf("deezer api error %d (%s): %w", apiErr.Code, apiErr.Message, ErrRateLimited)
	case 800:
		// 800 = Data not found
		return fmt.Errorf("deezer api error %d (%s): %w", apiErr.Code, apiErr.Message, ErrNotFound)
	default:
		return fmt.Errorf("deezer api error %d (%s): %s", apiErr.Code, apiErr.Type, apiErr.Message)
	}
}

func (c *DeezerClient) GetArtistImages(ctx context.Context, aliases []string) (string, error) {
	l := logger.FromContext(ctx)
	ordered := orderAliases("", aliases, maxAlternateAliases)
	if len(ordered) == 0 {
		return "", fmt.Errorf("GetArtistImages: %w", ErrNotFound)
	}

	for _, a := range ordered {
		resp := new(DeezerArtistResponse)
		err := c.getEntity(ctx, fmt.Sprintf(artistImageEndpoint, url.QueryEscape(a)), resp)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			return "", fmt.Errorf("GetArtistImages: %w", err)
		}
		if img := matchDeezerArtist(l, resp.Data, a); img != "" {
			return img, nil
		}
	}
	return "", fmt.Errorf("GetArtistImages: %w", ErrNotFound)
}

func (c *DeezerClient) GetAlbumImages(ctx context.Context, queryArtists, matchArtists []string, album string, albumAliases []string) (string, error) {
	titles := orderAliases(album, albumAliases, maxAlternateAliases)
	if len(titles) == 0 {
		return "", fmt.Errorf("GetAlbumImages: %w", ErrNotFound)
	}

	qArtists := cleanUniqueStrings(queryArtists)
	if len(qArtists) == 0 {
		return "", fmt.Errorf("GetAlbumImages: %w", ErrNotFound)
	}
	mArtists := cleanUniqueStrings(matchArtists)
	if len(mArtists) == 0 {
		mArtists = qArtists
	}

	l := logger.FromContext(ctx)
	for _, title := range titles {
		for _, sq := range albumSearchQueries(qArtists, title) {
			resp := new(DeezerAlbumResponse)
			err := c.getEntity(ctx, fmt.Sprintf(albumImageEndpoint, url.QueryEscape(sq.query)), resp)
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					continue
				}
				return "", fmt.Errorf("GetAlbumImages: %w", err)
			}
			if img := matchDeezerAlbum(l, resp.Data, mArtists, titles, sq.allowVarious); img != "" {
				return img, nil
			}
		}
	}
	return "", fmt.Errorf("GetAlbumImages: %w", ErrNotFound)
}

type albumQuery struct {
	query        string
	allowVarious bool
}

// albumSearchQueries returns deduplicated queries in strict order:
// 1. title + all canonical artists (when >1 artist)
// 2. title + each canonical artist
// 3. title only (allows "Various Artists" fallback when matching)
func albumSearchQueries(artists []string, album string) []albumQuery {
	out := make([]albumQuery, 0, len(artists)+2)
	seen := make(map[string]struct{}, len(artists)+2)
	add := func(q string, allowVarious bool) {
		key := normalizeMatchText(q)
		if key == "" {
			return
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, albumQuery{query: q, allowVarious: allowVarious})
	}

	if len(artists) > 1 {
		add(album+" "+strings.Join(artists, " "), false)
	}
	for _, a := range artists {
		add(album+" "+a, false)
	}
	add(album, true)
	return out
}

func matchDeezerArtist(l *zerolog.Logger, artists []DeezerArtist, target string) string {
	var fallback string
	for _, v := range artists {
		score := artworkTextMatch([]string{target}, v.Name, normalizeArtworkTextFallback)
		if score == 0 {
			l.Debug().Str("candidate", v.Name).Str("target", target).Str("reason", "name_mismatch").Msg("Deezer artist skipped")
			continue
		}
		if img := selectBestDeezerImage(v.PictureXL, v.PictureBig, v.PictureMd, v.PictureSm); img != "" {
			if score == 2 {
				l.Debug().Str("artist", target).Str("image", img).Msg("Deezer artist matched")
				return img
			}
			if fallback == "" {
				fallback = img
			}
			continue
		}
		l.Debug().Str("candidate", v.Name).Str("reason", "empty_or_placeholder").Msg("Deezer artist skipped")
	}
	if fallback != "" {
		l.Debug().Str("artist", target).Str("image", fallback).Msg("Deezer artist matched")
	}
	return fallback
}

// matchDeezerAlbum prefers exact titles, then conservative title variants, and
// prefers matching artists over "Various Artists" at the same title match level.
func matchDeezerAlbum(l *zerolog.Logger, albums []DeezerAlbum, matchArtists, matchTitles []string, allowVarious bool) string {
	bestMatch, bestScore := "", 0
	for _, v := range albums {
		titleScore := albumTitleMatch(matchTitles, v.Title)
		if titleScore == 0 {
			l.Debug().Str("candidate", v.Title).Strs("targets", matchTitles).Str("reason", "title_mismatch").Msg("Deezer album skipped")
			continue
		}
		img := selectBestDeezerImage(v.CoverXL, v.CoverBig, v.CoverMd, v.CoverSm)
		if img == "" {
			l.Debug().Str("candidate", v.Title).Str("artist", v.Artist.Name).Str("reason", "empty_or_placeholder").Msg("Deezer album skipped")
			continue
		}
		artistScore := artworkTextMatch(matchArtists, v.Artist.Name, normalizeArtworkTextFallback)
		if artistScore == 0 && (!allowVarious || normalizeMatchText(v.Artist.Name) != "various artists") {
			l.Debug().Str("candidate", v.Title).Str("artist", v.Artist.Name).Str("reason", "artist_mismatch").Msg("Deezer album skipped")
			continue
		}
		score := titleScore*3 + artistScore
		if score > bestScore {
			bestMatch, bestScore = img, score
		}
	}
	if bestMatch != "" {
		l.Debug().Strs("targets", matchTitles).Str("image", bestMatch).Msg("Deezer album matched")
	}
	return bestMatch
}

func selectBestDeezerImage(urls ...string) string {
	for _, u := range urls {
		u = strings.TrimSpace(u)
		if u == "" || isDeezerPlaceholder(u) {
			continue
		}
		return u
	}
	return ""
}

func isDeezerPlaceholder(rawURL string) bool {
	return strings.Contains(strings.ToLower(rawURL), deezerPlaceholderHash)
}

func normalizeMatchText(s string) string {
	s = strings.NewReplacer(
		"-", " ", // hyphen
		"\u2013", " ", // en dash
		"\u2014", " ", // em dash
		"\u2018", "'", // left single quote
		"\u2019", "'", // right single quote
	).Replace(s)
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

var (
	bracketedFeature     = regexp.MustCompile(`(?i)[(\[{]\s*(?:feat(?:uring)?|ft)\.?\s+[^()\[\]{}]+[)\]}]`)
	inlineFeature        = regexp.MustCompile(`(?i)\s+(?:feat(?:uring)?|ft)\.?\s+[^()\[\]{}<>–—-]+$`)
	albumSingleSuffix    = regexp.MustCompile(`(?i)\s*[-–—]\s*single\s*$`)
	albumSoundtrackLabel = regexp.MustCompile(`(?:\s*:\s*|\s+)original motion picture soundtrack\b`)
)

func normalizeAlbumTitleFallback(s string) string {
	s = normalizeArtworkTextFallback(albumSingleSuffix.ReplaceAllString(s, ""))
	return normalizeMatchText(albumSoundtrackLabel.ReplaceAllString(s, " "))
}

func normalizeArtworkTextFallback(s string) string {
	s = bracketedFeature.ReplaceAllString(s, " ")
	s = inlineFeature.ReplaceAllString(s, "")
	s = strings.NewReplacer("&", " and ", ",", " ").Replace(norm.NFD.String(s))
	latin := false
	s = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			if latin {
				return -1
			}
			return r
		}
		latin = unicode.Is(unicode.Latin, r)
		if unicode.Is(unicode.Ps, r) || unicode.Is(unicode.Pe, r) || r == '<' || r == '>' {
			return ' '
		}
		return r
	}, s)
	return normalizeMatchText(s)
}

func albumTitleMatch(titles []string, candidate string) int {
	return artworkTextMatch(titles, candidate, normalizeAlbumTitleFallback)
}

func artworkTextMatch(targets []string, candidate string, normalizeFallback func(string) string) int {
	exactCandidate := normalizeMatchText(candidate)
	if exactCandidate != "" {
		for _, target := range targets {
			if normalizeMatchText(target) == exactCandidate {
				return 2
			}
		}
	}
	candidate = normalizeFallback(candidate)
	if candidate != "" {
		for _, target := range targets {
			if normalizeFallback(target) == candidate {
				return 1
			}
		}
	}
	return 0
}

// orderAliases returns primary (when non-empty) followed by up to maxExtras unique alternates,
// ordered ASCII/romanized first then non-ASCII. Deduplicates using normalizeMatchText.
func orderAliases(primary string, aliases []string, maxExtras int) []string {
	out := make([]string, 0, len(aliases)+1)
	seen := make(map[string]struct{}, len(aliases)+1)
	if p := strings.TrimSpace(primary); p != "" {
		out = append(out, p)
		seen[normalizeMatchText(p)] = struct{}{}
	}

	cleaned := make([]string, 0, len(aliases))
	for _, a := range aliases {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		key := normalizeMatchText(a)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		cleaned = append(cleaned, a)
	}

	ascii := utils.RemoveNonAscii(cleaned)
	ordered := append(ascii, utils.RemoveInBoth(cleaned, ascii)...)
	if maxExtras > 0 && len(ordered) > maxExtras {
		ordered = ordered[:maxExtras]
	}
	return append(out, ordered...)
}

func cleanUniqueStrings(values []string) []string {
	filtered := make([]string, 0, len(values))
	for _, v := range values {
		if t := strings.TrimSpace(v); t != "" {
			filtered = append(filtered, t)
		}
	}
	return utils.UniqueIgnoringCase(filtered)
}

func parseRetryAfter(val string, now time.Time) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return defaultRateLimitCooldown
	}
	var d time.Duration
	if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
		d = time.Duration(secs) * time.Second
	} else if t, err := http.ParseTime(val); err == nil {
		d = t.Sub(now)
	}
	if d <= 0 {
		return defaultRateLimitCooldown
	}
	return min(max(d, minRateLimitCooldown), maxRateLimitCooldown)
}

func truncateForLog(body []byte) string {
	if len(body) <= maxLoggedBodyBytes {
		return string(body)
	}
	return string(body[:maxLoggedBodyBytes]) + "...(truncated)"
}
