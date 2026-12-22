package handlers

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gabehf/koito/imagecache"
	"github.com/gabehf/koito/internal/catalog"
	"github.com/gabehf/koito/internal/db"
	"github.com/gabehf/koito/internal/images"
	"github.com/gabehf/koito/internal/logger"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
)

const (
	cacheControlImmutable   = "public, max-age=2592000"
	cacheControlResolved    = "public, max-age=3600"
	cacheControlPlaceholder = "public, max-age=86400"
	cacheControlNoStore     = "no-store"
	entityRetryCooldown     = 60 * time.Second
)

type cooldownMap struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func newCooldownMap() *cooldownMap {
	return &cooldownMap{until: make(map[string]time.Time)}
}

func (c *cooldownMap) active(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.until[key]
	if !ok {
		return false
	}
	if time.Now().After(t) {
		delete(c.until, key)
		return false
	}
	return true
}

func (c *cooldownMap) set(key string, d time.Duration) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.until) > 256 {
		for k, t := range c.until {
			if now.After(t) {
				delete(c.until, k)
			}
		}
	}
	c.until[key] = now.Add(d)
}

// PlaceholderImageHandler serves the default SVG placeholder without hitting the DB or network.
// Used for entities whose DB row has image IS NULL AND image_source = 'NA'.
func PlaceholderImageHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		size, ok := parseImageSizeOr404(w, r, chi.URLParam(r, "filename"))
		if !ok {
			return
		}
		serveDefaultImage(w, size, cacheControlPlaceholder)
	}
}

// ImageHandler serves cached images by UUID and serves the default SVG when missing or unavailable.
// Routes:
//   - GET /image/{image_id}/{filename}: cached UUID image (redownloads once from image_source if missing on disk)
//   - GET /image/placeholder/{filename}: permanent fallback ('NA')
//   - GET /image/artist/{id}/{filename}: lazy fetch for pending artist (image IS NULL AND image_source IS NULL)
//   - GET /image/album/{id}/{filename}: lazy fetch for pending album (image IS NULL AND image_source IS NULL)
func ImageHandler(store db.ImageStore) http.HandlerFunc {
	var downloadGroup singleflight.Group
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		l := logger.FromContext(ctx)
		imageIdStr := chi.URLParam(r, "image_id")
		filename := chi.URLParam(r, "filename")

		size, ok := parseImageSizeOr404(w, r, filename)
		if !ok {
			return
		}

		imgid, err := uuid.Parse(imageIdStr)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if imgid == uuid.Nil {
			serveDefaultImage(w, size, cacheControlPlaceholder)
			return
		}

		info, err := imagecache.GetImage(imgid, filename)
		if err == nil {
			serveCachedImage(w, r, info, cacheControlImmutable)
			return
		}
		if !errors.Is(err, fs.ErrNotExist) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		src, err := store.GetImageSource(ctx, imgid)
		if errors.Is(err, db.ErrNotFound) {
			serveDefaultImage(w, size, cacheControlPlaceholder)
			return
		}
		if err != nil {
			l.Warn().Err(err).Str("image_id", imgid.String()).Msg("ImageHandler: Failed to get image source")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		_, dlErr, _ := downloadGroup.Do(imgid.String(), func() (any, error) {
			dlCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
			defer cancel()
			return nil, imagecache.DownloadImage(dlCtx, imgid, src)
		})
		if dlErr != nil {
			l.Warn().Err(dlErr).Str("image_id", imgid.String()).Str("src", src).Msg("ImageHandler: Failed to redownload missing image")
			if errors.Is(dlErr, images.ErrPermanentImageError) {
				serveDefaultImage(w, size, cacheControlPlaceholder)
				return
			}
			serveDefaultImage(w, size, cacheControlNoStore)
			return
		}

		info, err = imagecache.GetImage(imgid, filename)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		serveCachedImage(w, r, info, cacheControlImmutable)
	}
}

type ensureResult struct {
	imgID  uuid.UUID
	imgSrc string
}

// ArtistImageHandler lazily fetches and caches a pending artist image.
func ArtistImageHandler(store db.ArtistStore) http.HandlerFunc {
	return entityImageHandler("artist", func(ctx context.Context, id int32) (uuid.UUID, string, error) {
		return catalog.EnsureArtistImage(ctx, store, id)
	})
}

// AlbumImageHandler lazily fetches and caches a pending album image.
func AlbumImageHandler(store db.AlbumStore) http.HandlerFunc {
	return entityImageHandler("album", func(ctx context.Context, id int32) (uuid.UUID, string, error) {
		return catalog.EnsureAlbumImage(ctx, store, id)
	})
}

func entityImageHandler(kind string, ensure func(context.Context, int32) (uuid.UUID, string, error)) http.HandlerFunc {
	var sfGroup singleflight.Group
	cooldowns := newCooldownMap()

	return func(w http.ResponseWriter, r *http.Request) {
		filename := chi.URLParam(r, "filename")
		size, ok := parseImageSizeOr404(w, r, filename)
		if !ok {
			return
		}

		id64, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 32)
		if err != nil || id64 <= 0 {
			http.NotFound(w, r)
			return
		}
		id := int32(id64)
		key := fmt.Sprintf("%s:%d", kind, id)

		if cooldowns.active(key) {
			serveDefaultImage(w, size, cacheControlNoStore)
			return
		}

		// All response writes stay outside singleflight.Do so concurrent callers each receive a body.
		// Detach from the first caller's cancellation so one aborted tab cannot cancel sibling waiters.
		val, err, _ := sfGroup.Do(key, func() (any, error) {
			fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 20*time.Second)
			defer cancel()
			imgID, imgSrc, ensureErr := ensure(fetchCtx, id)
			return ensureResult{imgID: imgID, imgSrc: imgSrc}, ensureErr
		})
		res, _ := val.(ensureResult)

		if res.imgID != uuid.Nil {
			info, getErr := imagecache.GetImage(res.imgID, filename)
			if getErr != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			serveCachedImage(w, r, info, cacheControlResolved)
			return
		}
		if res.imgSrc == catalog.ImageSourceUnavailable || errors.Is(err, images.ErrNotFound) {
			serveDefaultImage(w, size, cacheControlPlaceholder)
			return
		}
		if errors.Is(err, db.ErrNotFound) {
			http.NotFound(w, r)
			return
		}

		// Transient error: keep DB as NULL/NULL and avoid hammering per-item failures.
		if !errors.Is(err, images.ErrRateLimited) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			cooldowns.set(key, entityRetryCooldown)
		}
		serveDefaultImage(w, size, cacheControlNoStore)
	}
}

func parseImageSizeOr404(w http.ResponseWriter, r *http.Request, filename string) (imagecache.ImageSize, bool) {
	size, err := imagecache.ParseImageSize(filename)
	if err != nil {
		http.NotFound(w, r)
		return "", false
	}
	return size, true
}

func serveCachedImage(w http.ResponseWriter, r *http.Request, info *imagecache.ImageInfo, cacheControl string) {
	w.Header().Set("Content-Type", info.Mime)
	w.Header().Set("Cache-Control", cacheControl)
	http.ServeFile(w, r, info.Path)
}

func defaultSVG(size imagecache.ImageSize) []byte {
	px := size.Width()
	icon := `<path d="M263.999786,3641.05125 L263.999786,3650.60392 C263.999786,3652.8603 262.302786,3654.83873 260.103786,3654.89616 C257.683786,3654.95873 255.733786,3652.8162 256.029786,3650.287 C256.233786,3648.54036 257.568786,3647.07167 259.257786,3646.7609 C260.262786,3646.57527 261.215786,3646.77629 261.999786,3647.2409 L261.999786,3642.07688 C261.999786,3641.51073 261.551786,3641.05125 260.999786,3641.05125 L252.999786,3641.05125 C252.447786,3641.05125 251.999786,3641.51073 251.999786,3642.07688 L251.999786,3654.70642 C251.999786,3656.9628 250.302786,3658.94123 248.103786,3658.99866 C245.683786,3659.06123 243.733786,3656.9187 244.029786,3654.3895 C244.233786,3652.64286 245.568786,3651.17417 247.257786,3650.86341 C248.262786,3650.67777 249.215786,3650.87879 249.999786,3651.3434 L249.999786,3641.05125 C249.999786,3639.91793 250.895786,3639 251.999786,3639 L261.999786,3639 C263.104786,3639 263.999786,3639.91793 263.999786,3641.05125" transform="scale(0.5) translate(-244, -3639) translate(9, 12)" fill="%s"/>`
	return []byte(fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg"
        width="%d"
        height="%d"
        viewBox="0 0 20 20"
        style="background:#eeeeee">
        %s
    </svg>`, px, px, fmt.Sprintf(icon, "#aaaaaa")))
}

func serveDefaultImage(w http.ResponseWriter, size imagecache.ImageSize, cacheControl string) {
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", cacheControl)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(defaultSVG(size))
}
