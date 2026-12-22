// Package images defines album and artist image providers and shared image download helpers.
package images

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gabehf/koito/internal/logger"
	"github.com/google/uuid"
)

var (
	// ErrNotFound indicates no enabled image provider had an image for the entity.
	ErrNotFound = errors.New("image not found")
	// ErrRateLimited indicates a provider rejected requests due to quota/rate limiting.
	ErrRateLimited = errors.New("image provider rate limited")
	// ErrPermanentImageError indicates a resolved image URL is permanently unusable (404/410/non-image).
	ErrPermanentImageError = errors.New("image permanently unavailable")
	// ErrNoProviders indicates no image providers are configured/enabled.
	ErrNoProviders = errors.New("no image providers enabled")
)

var sharedHTTPClient = &http.Client{Timeout: 10 * time.Second}

type ImageSource struct {
	userAgent         string
	deezerEnabled     bool
	deezerC           *DeezerClient
	appleMusicEnabled bool
	appleMusicC       *appleMusicClient
	subsonicEnabled   bool
	subsonicC         *SubsonicClient
	lastfmEnabled     bool
	lastfmC           *LastFMClient
	caaEnabled        bool
}

type ImageSourceOpts struct {
	UserAgent        string
	EnableCAA        bool
	EnableAppleMusic bool
	EnableDeezer     bool
	EnableSubsonic   bool
	EnableLastFM     bool
}

var once sync.Once
var imgsrc ImageSource

type ArtistImageOpts struct {
	Aliases []string
	MBID    *uuid.UUID
}

type AlbumImageOpts struct {
	// Artists holds canonical artist names used to build search queries.
	Artists []string
	// MatchArtists holds all acceptable artist names/aliases for matching responses.
	// Defaults to Artists when empty.
	MatchArtists      []string
	Album             string
	AlbumAliases      []string
	ReleaseMbzID      *uuid.UUID
	ReleaseGroupMbzID *uuid.UUID
}

const (
	caaBaseUrl           = "https://coverartarchive.org"
	maxImageDownloadSize = 20 << 20 // 20 MiB
)

type limitedReadCloser struct {
	io.Reader
	io.Closer
}

// Initialize configures enabled image providers once at startup.
func Initialize(opts ImageSourceOpts) {
	once.Do(func() {
		imgsrc.userAgent = opts.UserAgent
		if opts.EnableCAA {
			imgsrc.caaEnabled = true
		}
		if opts.EnableDeezer {
			imgsrc.deezerEnabled = true
			imgsrc.deezerC = NewDeezerClient()
		}
		if opts.EnableAppleMusic {
			imgsrc.appleMusicEnabled = true
			imgsrc.appleMusicC = newAppleMusicClient()
		}
		if opts.EnableSubsonic {
			imgsrc.subsonicEnabled = true
			imgsrc.subsonicC = NewSubsonicClient()
		}
		if opts.EnableLastFM {
			imgsrc.lastfmEnabled = true
			imgsrc.lastfmC = NewLastFMClient()
		}
	})
}

func Shutdown() {
	if imgsrc.deezerC != nil {
		imgsrc.deezerC.Shutdown()
	}
	if imgsrc.subsonicC != nil && imgsrc.subsonicC.requestQueue != nil {
		imgsrc.subsonicC.requestQueue.Shutdown()
	}
	if imgsrc.lastfmC != nil && imgsrc.lastfmC.requestQueue != nil {
		imgsrc.lastfmC.requestQueue.Shutdown()
	}
}

func recordTransientErr(current, next error) error {
	if next == nil || errors.Is(next, ErrNotFound) {
		return current
	}
	if errors.Is(next, ErrRateLimited) || current == nil {
		return next
	}
	return current
}

func GetArtistImage(ctx context.Context, opts ArtistImageOpts) (string, error) {
	l := logger.FromContext(ctx)
	if !imgsrc.appleMusicEnabled && !imgsrc.deezerEnabled && !imgsrc.subsonicEnabled && !imgsrc.lastfmEnabled {
		l.Warn().Msg("GetArtistImage: No image providers are enabled")
		return "", ErrNoProviders
	}
	if len(opts.Aliases) == 0 {
		return "", ErrNotFound
	}

	var transientErr error
	if imgsrc.subsonicEnabled {
		img, err := imgsrc.subsonicC.GetArtistImage(ctx, opts.MBID, opts.Aliases[0])
		if err != nil {
			l.Debug().Err(err).Msg("GetArtistImage: Subsonic lookup failed")
			transientErr = recordTransientErr(transientErr, err)
		} else if img != "" {
			return img, nil
		}
	}
	if imgsrc.appleMusicEnabled {
		img, err := imgsrc.appleMusicC.GetArtistImage(ctx, opts.Aliases)
		if err != nil {
			l.Debug().Err(err).Msg("GetArtistImage: Apple Music lookup failed")
			transientErr = recordTransientErr(transientErr, err)
		} else if img != "" {
			return img, nil
		}
	}
	if imgsrc.deezerEnabled {
		img, err := imgsrc.deezerC.GetArtistImages(ctx, opts.Aliases)
		if err != nil {
			l.Debug().Err(err).Msg("GetArtistImage: Deezer lookup failed")
			transientErr = recordTransientErr(transientErr, err)
		} else if img != "" {
			return img, nil
		}
	}
	if imgsrc.lastfmEnabled {
		img, err := imgsrc.lastfmC.GetArtistImage(ctx, opts.MBID, opts.Aliases[0])
		if err != nil {
			l.Debug().Err(err).Msg("GetArtistImage: LastFM lookup failed")
			transientErr = recordTransientErr(transientErr, err)
		} else if img != "" {
			return img, nil
		}
	}

	if transientErr != nil {
		return "", transientErr
	}
	return "", ErrNotFound
}

func GetAlbumImage(ctx context.Context, opts AlbumImageOpts) (string, error) {
	l := logger.FromContext(ctx)
	if !imgsrc.subsonicEnabled && !imgsrc.caaEnabled && !imgsrc.lastfmEnabled && !imgsrc.appleMusicEnabled && !imgsrc.deezerEnabled {
		l.Warn().Msg("GetAlbumImage: No image providers are enabled")
		return "", ErrNoProviders
	}

	var transientErr error
	if imgsrc.subsonicEnabled && len(opts.Artists) > 0 {
		img, err := imgsrc.subsonicC.GetAlbumImage(ctx, opts.ReleaseMbzID, opts.Artists[0], opts.Album)
		if err != nil {
			l.Debug().Err(err).Msg("GetAlbumImage: Subsonic lookup failed")
			transientErr = recordTransientErr(transientErr, err)
		} else if img != "" {
			return img, nil
		}
	}
	if imgsrc.caaEnabled {
		img, err := fetchCAAAlbumImage(ctx, opts.ReleaseMbzID, opts.ReleaseGroupMbzID)
		if err != nil {
			transientErr = recordTransientErr(transientErr, err)
		} else if img != "" {
			return img, nil
		}
	}
	if imgsrc.lastfmEnabled && len(opts.Artists) > 0 {
		img, err := imgsrc.lastfmC.GetAlbumImage(ctx, opts.ReleaseMbzID, opts.Artists[0], opts.Album)
		if err != nil {
			l.Debug().Err(err).Msg("GetAlbumImage: LastFM lookup failed")
			transientErr = recordTransientErr(transientErr, err)
		} else if img != "" {
			return img, nil
		}
	}
	if imgsrc.appleMusicEnabled {
		img, err := imgsrc.appleMusicC.GetAlbumImage(ctx, opts)
		if err != nil {
			l.Debug().Err(err).Msg("GetAlbumImage: Apple Music lookup failed")
			transientErr = recordTransientErr(transientErr, err)
		} else if img != "" {
			return img, nil
		}
	}
	if imgsrc.deezerEnabled {
		img, err := imgsrc.deezerC.GetAlbumImages(ctx, opts.Artists, opts.MatchArtists, opts.Album, opts.AlbumAliases)
		if err != nil {
			l.Debug().Err(err).Msg("GetAlbumImage: Deezer lookup failed")
			transientErr = recordTransientErr(transientErr, err)
		} else if img != "" {
			return img, nil
		}
	}

	if transientErr != nil {
		return "", transientErr
	}
	return "", ErrNotFound
}

func fetchCAAAlbumImage(ctx context.Context, releaseID, releaseGroupID *uuid.UUID) (string, error) {
	l := logger.FromContext(ctx)
	candidates := make([]string, 0, 2)
	if releaseID != nil && *releaseID != uuid.Nil {
		candidates = append(candidates, fmt.Sprintf("%s/release/%s/front", caaBaseUrl, releaseID.String()))
	}
	if releaseGroupID != nil && *releaseGroupID != uuid.Nil {
		candidates = append(candidates, fmt.Sprintf("%s/release-group/%s/front", caaBaseUrl, releaseGroupID.String()))
	}

	var transientErr error
	for _, target := range candidates {
		req, err := newImageRequest(ctx, http.MethodHead, target)
		if err != nil {
			return "", err
		}
		resp, err := sharedHTTPClient.Do(req)
		if err != nil {
			l.Debug().Err(err).Str("url", target).Msg("GetAlbumImage: CoverArtArchive request failed")
			transientErr = recordTransientErr(transientErr, err)
			continue
		}
		resp.Body.Close()

		if resp.StatusCode == http.StatusOK {
			return target, nil
		}
		l.Debug().Int("status", resp.StatusCode).Str("url", target).Msg("GetAlbumImage: CoverArtArchive returned non-OK")
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			transientErr = recordTransientErr(transientErr, fmt.Errorf("CoverArtArchive status %d", resp.StatusCode))
		}
	}
	if transientErr != nil {
		return "", transientErr
	}
	return "", ErrNotFound
}

func newImageRequest(ctx context.Context, method, rawURL string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if imgsrc.userAgent != "" {
		req.Header.Set("User-Agent", imgsrc.userAgent)
	}
	return req, nil
}

// FetchImage performs a single GET request and validates status and Content-Type.
// Returns ErrPermanentImageError for 404/410/non-image responses and ErrRateLimited for 429.
func FetchImage(ctx context.Context, rawURL string) (io.ReadCloser, error) {
	req, err := newImageRequest(ctx, http.MethodGet, rawURL)
	if err != nil {
		return nil, fmt.Errorf("FetchImage: %w", err)
	}
	resp, err := sharedHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("FetchImage: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
			return nil, fmt.Errorf("FetchImage: status %d: %w", resp.StatusCode, ErrPermanentImageError)
		case resp.StatusCode == http.StatusTooManyRequests:
			return nil, fmt.Errorf("FetchImage: status %d: %w", resp.StatusCode, ErrRateLimited)
		default:
			return nil, fmt.Errorf("FetchImage: unexpected status %s", resp.Status)
		}
	}

	contentType := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(contentType, "image/") {
		resp.Body.Close()
		return nil, fmt.Errorf("FetchImage: content type %q: %w", contentType, ErrPermanentImageError)
	}
	return limitedReadCloser{
		Reader: io.LimitReader(resp.Body, maxImageDownloadSize),
		Closer: resp.Body,
	}, nil
}

// ValidateImageURL checks that rawURL points to a valid image via a HEAD request.
func ValidateImageURL(rawURL string) error {
	req, err := newImageRequest(context.Background(), http.MethodHead, rawURL)
	if err != nil {
		return fmt.Errorf("ValidateImageURL: %w", err)
	}
	resp, err := sharedHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("ValidateImageURL: http.Head: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ValidateImageURL: HEAD request failed, status code: %d", resp.StatusCode)
	}
	contentType := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(contentType, "image/") {
		return fmt.Errorf("ValidateImageURL: URL does not point to an image, content type: %s", contentType)
	}
	return nil
}
