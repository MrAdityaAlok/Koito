package images

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gabehf/koito/internal/cfg"
	"github.com/gabehf/koito/internal/logger"
	"github.com/rs/zerolog"
)

const (
	appleMusicWebURL       = "https://music.apple.com/us/browse"
	appleMusicCatalogURL   = "https://amp-api.music.apple.com/v1/catalog"
	appleMusicOrigin       = "https://music.apple.com"
	appleMusicUserAgent    = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Safari/537.36"
	appleMusicScrapeLimit  = 12 << 20
	appleMusicTokenBackoff = 30 * time.Minute
)

var (
	appleMusicScriptPattern = regexp.MustCompile(`(?i)<script\b[^>]*\bsrc\s*=\s*["'](/assets/index[A-Za-z0-9._~-]+\.js)["']`)
	appleMusicTokenPattern  = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`)
	// Normalize spaces between dotted initials for matching (e.g. "M. M. Keravani" and "M.M. Keravani")
	appleMusicArtistInitials = regexp.MustCompile(`\b(?:[a-z]\.\s*)+[a-z]\.`)
)

type appleMusicClient struct {
	webURL     string
	catalogURL string
	storefront string
	client     *http.Client
	tokenLock  chan struct{}

	token      string
	tokenUntil time.Time
	rejected   string
	retryAfter time.Time
	cooldown   atomic.Int64
}

type appleMusicAlbum struct {
	Attributes *appleMusicAlbumAttributes `json:"attributes"`
}

type appleMusicAlbumAttributes struct {
	Name       string             `json:"name"`
	ArtistName string             `json:"artistName"`
	Artwork    *appleMusicArtwork `json:"artwork"`
}

type appleMusicArtwork struct {
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

type appleMusicArtist struct {
	Attributes *appleMusicArtistAttributes `json:"attributes"`
}

type appleMusicArtistAttributes struct {
	Name    string             `json:"name"`
	Artwork *appleMusicArtwork `json:"artwork"`
}

type appleMusicSearchResponse struct {
	Results *struct {
		Albums *struct {
			Data *[]appleMusicAlbum `json:"data"`
		} `json:"albums"`
		Artists *struct {
			Data *[]appleMusicArtist `json:"data"`
		} `json:"artists"`
	} `json:"results"`
}

func newAppleMusicClient() *appleMusicClient {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 20 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	transport.MaxConnsPerHost = 16
	transport.MaxIdleConnsPerHost = 16
	return &appleMusicClient{
		webURL:     appleMusicWebURL,
		catalogURL: appleMusicCatalogURL,
		storefront: cfg.AppleMusicStorefront(),
		client:     &http.Client{Timeout: 30 * time.Second, Transport: transport},
		tokenLock:  make(chan struct{}, 1),
	}
}

func (c *appleMusicClient) acquireTokenLock(ctx context.Context) error {
	select {
	case c.tokenLock <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *appleMusicClient) currentToken(ctx context.Context) (string, error) {
	if err := c.acquireTokenLock(ctx); err != nil {
		return "", err
	}
	defer func() { <-c.tokenLock }()

	now := time.Now()
	if c.token != "" && now.Add(time.Minute).Before(c.tokenUntil) {
		return c.token, nil
	}
	if now.Before(c.retryAfter) {
		logger.FromContext(ctx).Debug().Time("retry_after", c.retryAfter).Msg("Apple Music token refresh is in backoff")
		return "", errors.New("apple music token refresh is temporarily unavailable")
	}
	logger.FromContext(ctx).Debug().Msg("Apple Music refreshing web-player token")
	token, expiry, err := c.scrapeToken(ctx)
	if err != nil {
		if ctx.Err() == nil {
			c.retryAfter = time.Now().Add(appleMusicTokenBackoff)
		}
		return "", fmt.Errorf("apple music token refresh: %w", err)
	}
	c.token, c.tokenUntil = token, expiry
	c.retryAfter = time.Time{}
	logger.FromContext(ctx).Debug().Time("expires_at", expiry).Msg("Apple Music web-player token refreshed")
	return token, nil
}

func (c *appleMusicClient) rejectToken(ctx context.Context, token string, backoff bool) error {
	if err := c.acquireTokenLock(ctx); err != nil {
		return err
	}
	defer func() { <-c.tokenLock }()
	if c.token == token {
		c.token = ""
		c.tokenUntil = time.Time{}
		c.rejected = token
		if backoff {
			c.retryAfter = time.Now().Add(appleMusicTokenBackoff)
		}
	}
	return nil
}

func (c *appleMusicClient) scrapeToken(ctx context.Context) (string, time.Time, error) {
	html, err := c.getPublic(ctx, c.webURL)
	if err != nil {
		return "", time.Time{}, err
	}
	webURL, err := url.Parse(c.webURL)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("apple music web URL: %w", err)
	}
	matches := appleMusicScriptPattern.FindAllSubmatch(html, -1)
	logger.FromContext(ctx).Debug().Int("script_count", len(matches)).Msg("Apple Music web-player scripts found")
	seen := make(map[string]bool)
	var scriptErr error
	for _, match := range matches {
		path := string(match[1])
		if seen[path] {
			continue
		}
		seen[path] = true
		scriptURL := webURL.ResolveReference(&url.URL{Path: path})
		script, err := c.getPublic(ctx, scriptURL.String())
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, ErrRateLimited) {
				return "", time.Time{}, err
			}
			if scriptErr == nil {
				scriptErr = err
			}
			continue
		}
		for _, raw := range appleMusicTokenPattern.FindAll(script, -1) {
			token := string(raw)
			if token == c.rejected {
				continue
			}
			expiry, ok := appleMusicTokenExpiry(token)
			if ok && time.Now().Add(time.Minute).Before(expiry) {
				return token, expiry, nil
			}
		}
	}
	if scriptErr != nil {
		return "", time.Time{}, fmt.Errorf("apple music script fetch: %w", scriptErr)
	}
	return "", time.Time{}, errors.New("no usable Apple Music web-player token found")
}

func appleMusicTokenExpiry(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	header, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var h struct {
		KeyID string `json:"kid"`
	}
	var p struct {
		Issuer string `json:"iss"`
		Expiry int64  `json:"exp"`
	}
	if json.Unmarshal(header, &h) != nil || json.Unmarshal(payload, &p) != nil ||
		(h.KeyID != "WebPlayKid" && p.Issuer != "AMPWebPlay") || p.Expiry <= 0 {
		return time.Time{}, false
	}
	return time.Unix(p.Expiry, 0), true
}

func (c *appleMusicClient) getPublic(ctx context.Context, target string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("apple music public request: %w", err)
	}
	req.Header.Set("User-Agent", appleMusicUserAgent)
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("apple music public request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		c.setCooldown(resp.Header.Get("Retry-After"))
		return nil, fmt.Errorf("apple music public request HTTP %d: %w", resp.StatusCode, ErrRateLimited)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("apple music public request HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, appleMusicScrapeLimit+1))
	if err != nil {
		return nil, fmt.Errorf("apple music public response: %w", err)
	}
	if len(body) > appleMusicScrapeLimit {
		return nil, errors.New("apple music public response exceeds size limit")
	}
	return body, nil
}

func (c *appleMusicClient) setCooldown(retryAfter string) {
	now := time.Now()
	until := now.Add(parseRetryAfter(retryAfter, now)).UnixNano()
	for {
		current := c.cooldown.Load()
		if current >= until || c.cooldown.CompareAndSwap(current, until) {
			return
		}
	}
}

func (c *appleMusicClient) search(ctx context.Context, term string) ([]appleMusicAlbum, error) {
	response, err := c.searchCatalog(ctx, term, "albums")
	if err != nil {
		return nil, err
	}
	if response.Results.Albums == nil {
		return nil, nil
	}
	if response.Results.Albums.Data == nil {
		return nil, errors.New("apple music catalog response missing albums")
	}
	return *response.Results.Albums.Data, nil
}

func (c *appleMusicClient) searchArtists(ctx context.Context, term string) ([]appleMusicArtist, error) {
	response, err := c.searchCatalog(ctx, term, "artists")
	if err != nil {
		return nil, err
	}
	if response.Results.Artists == nil {
		return nil, nil
	}
	if response.Results.Artists.Data == nil {
		return nil, errors.New("apple music catalog response missing artists")
	}
	return *response.Results.Artists.Data, nil
}

func (c *appleMusicClient) searchCatalog(ctx context.Context, term, kind string) (*appleMusicSearchResponse, error) {
	for attempt := 0; attempt < 2; attempt++ {
		if time.Now().UnixNano() < c.cooldown.Load() {
			logger.FromContext(ctx).Debug().Msg("Apple Music: skipping request during rate-limit cooldown")
			return nil, fmt.Errorf("apple music cooldown active: %w", ErrRateLimited)
		}
		token, err := c.currentToken(ctx)
		if err != nil {
			return nil, err
		}
		if time.Now().UnixNano() < c.cooldown.Load() {
			logger.FromContext(ctx).Debug().Msg("Apple Music: skipping request during rate-limit cooldown")
			return nil, fmt.Errorf("apple music cooldown active: %w", ErrRateLimited)
		}
		results, status, err := c.searchWithToken(ctx, term, kind, token)
		if status != http.StatusUnauthorized {
			return results, err
		}
		logger.FromContext(ctx).Debug().Int("attempt", attempt+1).Msg("Apple Music catalog rejected token")
		if err := c.rejectToken(ctx, token, attempt == 1); err != nil {
			return nil, err
		}
	}
	return nil, errors.New("apple music catalog rejected refreshed token")
}

func (c *appleMusicClient) searchWithToken(ctx context.Context, term, kind, token string) (*appleMusicSearchResponse, int, error) {
	target, err := url.Parse(c.catalogURL)
	if err != nil {
		return nil, 0, fmt.Errorf("apple music catalog URL: %w", err)
	}
	target.Path = strings.TrimRight(target.Path, "/") + "/" + c.storefront + "/search"
	params := target.Query()
	params.Set("term", term)
	params.Set("types", kind)
	params.Set("limit", "10")
	target.RawQuery = params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, 0, fmt.Errorf("apple music catalog request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", appleMusicUserAgent)
	req.Header.Set("Origin", appleMusicOrigin)
	req.Header.Set("Referer", appleMusicOrigin+"/")
	start := time.Now()
	resp, err := c.client.Do(req)
	if err != nil {
		logger.FromContext(ctx).Debug().Err(err).Str("term", term).Int64("elapsed_ms", time.Since(start).Milliseconds()).Msg("Apple Music catalog request failed")
		return nil, 0, fmt.Errorf("apple music catalog request: %w", err)
	}
	defer resp.Body.Close()
	logger.FromContext(ctx).Debug().
		Str("method", http.MethodGet).
		Str("term", term).
		Str("type", kind).
		Str("storefront", c.storefront).
		Int("status", resp.StatusCode).
		Int64("elapsed_ms", time.Since(start).Milliseconds()).
		Msg("Apple Music catalog response")
	if resp.StatusCode == http.StatusTooManyRequests {
		c.setCooldown(resp.Header.Get("Retry-After"))
		logger.FromContext(ctx).Warn().Int("status", resp.StatusCode).Msg("Apple Music rate limited")
		return nil, resp.StatusCode, fmt.Errorf("apple music catalog HTTP %d: %w", resp.StatusCode, ErrRateLimited)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("apple music catalog HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes+1))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("apple music catalog response: %w", err)
	}
	if len(body) > maxResponseBodyBytes {
		return nil, resp.StatusCode, errors.New("apple music catalog response exceeds size limit")
	}
	var response appleMusicSearchResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("apple music catalog decode: %w", err)
	}
	if response.Results == nil {
		return nil, resp.StatusCode, errors.New("apple music catalog response missing results")
	}
	return &response, resp.StatusCode, nil
}

func (c *appleMusicClient) GetArtistImage(ctx context.Context, aliases []string) (string, error) {
	ordered := orderAliases("", aliases, maxAlternateAliases)
	if len(ordered) == 0 {
		return "", ErrNotFound
	}
	l := logger.FromContext(ctx)
	var transientErr error
	for _, alias := range ordered {
		artists, err := c.searchArtists(ctx, alias)
		if err != nil {
			return "", err
		}
		l.Debug().Str("term", alias).Int("result_count", len(artists)).Msg("Apple Music artist search results")
		image, err := matchAppleMusicArtist(l, artists, alias)
		if image != "" {
			return image, nil
		}
		transientErr = recordTransientErr(transientErr, err)
	}
	if transientErr != nil {
		return "", transientErr
	}
	return "", ErrNotFound
}

func matchAppleMusicArtist(l *zerolog.Logger, artists []appleMusicArtist, target string) (string, error) {
	bestImage, bestScore := "", 0
	var bestName string
	var invalidArtwork error
	for _, artist := range artists {
		a := artist.Attributes
		if a == nil || strings.TrimSpace(a.Name) == "" {
			invalidArtwork = errors.New("apple music artist missing name")
			l.Debug().Str("reason", "missing_metadata").Msg("Apple Music artist skipped")
			continue
		}
		score := artworkTextMatch([]string{target}, a.Name, normalizeArtworkTextFallback)
		if score == 0 {
			l.Debug().Str("candidate", a.Name).Str("target", target).Str("reason", "name_mismatch").Msg("Apple Music artist skipped")
			continue
		}
		if a.Artwork == nil || a.Artwork.URL == "" {
			invalidArtwork = errors.New("apple music matching artist missing artwork")
			l.Debug().Str("candidate", a.Name).Str("reason", "missing_artwork").Msg("Apple Music artist skipped")
			continue
		}
		image, err := appleMusicArtworkURL(a.Artwork.URL, a.Artwork.Width, a.Artwork.Height)
		if err != nil {
			invalidArtwork = err
			l.Debug().Err(err).Str("candidate", a.Name).Str("reason", "invalid_artwork").Msg("Apple Music artist skipped")
			continue
		}
		if score > bestScore {
			bestImage, bestScore, bestName = image, score, a.Name
		}
	}
	if bestImage != "" {
		l.Debug().Str("candidate", bestName).Str("artist", target).Str("image", bestImage).Msg("Apple Music artist matched")
		return bestImage, nil
	}
	return "", invalidArtwork
}

func (c *appleMusicClient) GetAlbumImage(ctx context.Context, opts AlbumImageOpts) (string, error) {
	titles := orderAliases(opts.Album, opts.AlbumAliases, maxAlternateAliases)
	artists := cleanUniqueStrings(opts.Artists)
	if len(titles) == 0 || len(artists) == 0 {
		return "", ErrNotFound
	}
	matchArtists := cleanUniqueStrings(opts.MatchArtists)
	if len(matchArtists) == 0 {
		matchArtists = artists
	}
	l := logger.FromContext(ctx)
	for _, title := range titles {
		for _, query := range albumSearchQueries(artists, title) {
			albums, err := c.search(ctx, query.query)
			if err != nil {
				return "", err
			}
			l.Debug().Str("term", query.query).Int("result_count", len(albums)).Bool("allow_various", query.allowVarious).Msg("Apple Music album search results")
			image, err := matchAppleMusicAlbum(l, albums, matchArtists, titles, query.allowVarious)
			if err != nil {
				return "", err
			}
			if image != "" {
				return image, nil
			}
		}
	}
	return "", ErrNotFound
}

func matchAppleMusicAlbum(l *zerolog.Logger, albums []appleMusicAlbum, artists, titles []string, allowVarious bool) (string, error) {
	bestImage, bestScore := "", 0
	var bestTitle, bestArtist string
	var invalidArtwork error
	for _, album := range albums {
		a := album.Attributes
		if a == nil || strings.TrimSpace(a.Name) == "" || strings.TrimSpace(a.ArtistName) == "" {
			invalidArtwork = errors.New("apple music album missing title or artist")
			l.Debug().Str("reason", "missing_metadata").Msg("Apple Music album skipped")
			continue
		}
		titleScore := albumTitleMatch(titles, a.Name)
		if titleScore == 0 {
			l.Debug().Str("candidate", a.Name).Strs("targets", titles).Str("reason", "title_mismatch").Msg("Apple Music album skipped")
			continue
		}
		artistScore := artworkTextMatch(artists, a.ArtistName, normalizeAppleMusicAlbumArtist)
		if artistScore > 0 {
			artistScore++
		} else {
			// Apple may combine album artists in artistName, separated by commas and a final " & ".
			// Match individual credits only as a weaker fallback than matching the full credit.
			credits := strings.Split(a.ArtistName, " & ")
			if len(credits) > 1 {
				for _, credit := range credits {
					if strings.Contains(credit, ",") {
						credits = append(credits, strings.Split(credit, ",")...)
					}
				}
				for _, credit := range credits {
					if artworkTextMatch(artists, credit, normalizeAppleMusicAlbumArtist) > 0 {
						artistScore = 1
						break
					}
				}
			}
		}
		if artistScore == 0 && (!allowVarious || normalizeMatchText(a.ArtistName) != "various artists") {
			l.Debug().Str("candidate", a.Name).Str("artist", a.ArtistName).Strs("targets", artists).Str("reason", "artist_mismatch").Msg("Apple Music album skipped")
			continue
		}
		if a.Artwork == nil || a.Artwork.URL == "" {
			invalidArtwork = errors.New("apple music matching album missing artwork")
			l.Debug().Str("candidate", a.Name).Str("artist", a.ArtistName).Str("reason", "missing_artwork").Msg("Apple Music album skipped")
			continue
		}
		image, err := appleMusicArtworkURL(a.Artwork.URL, a.Artwork.Width, a.Artwork.Height)
		if err != nil {
			invalidArtwork = err
			l.Debug().Err(err).Str("candidate", a.Name).Str("artist", a.ArtistName).Str("reason", "invalid_artwork").Msg("Apple Music album skipped")
			continue
		}
		score := titleScore*4 + artistScore
		if score > bestScore {
			bestImage, bestScore = image, score
			bestTitle, bestArtist = a.Name, a.ArtistName
		}
	}
	if bestImage != "" {
		l.Debug().Str("candidate", bestTitle).Str("artist", bestArtist).Strs("targets", titles).Str("image", bestImage).Int("score", bestScore).Msg("Apple Music album matched")
		return bestImage, nil
	}
	return "", invalidArtwork
}

func normalizeAppleMusicAlbumArtist(s string) string {
	s = normalizeArtworkTextFallback(s)
	return appleMusicArtistInitials.ReplaceAllStringFunc(s, func(initials string) string {
		return strings.ReplaceAll(initials, " ", "")
	})
}

func appleMusicArtworkURL(template string, width, height int) (string, error) {
	if width <= 0 || height <= 0 || !strings.Contains(template, "{w}") || !strings.Contains(template, "{h}") {
		return "", errors.New("apple music artwork has invalid dimensions or URL template")
	}
	replacer := strings.NewReplacer("{w}", strconv.Itoa(min(width, 1200)), "{h}", strconv.Itoa(min(height, 1200)))
	image := replacer.Replace(template)
	parsed, err := url.Parse(image)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil || parsed.Port() != "" ||
		!strings.HasSuffix(strings.ToLower(parsed.Hostname()), ".mzstatic.com") {
		return "", errors.New("apple music artwork has invalid URL")
	}
	return image, nil
}
