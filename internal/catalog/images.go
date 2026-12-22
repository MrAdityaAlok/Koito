package catalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/gabehf/koito/imagecache"
	"github.com/gabehf/koito/internal/cfg"
	"github.com/gabehf/koito/internal/db"
	"github.com/gabehf/koito/internal/images"
	"github.com/gabehf/koito/internal/logger"
	"github.com/gabehf/koito/internal/models"
	"github.com/gabehf/koito/internal/utils"
	"github.com/google/uuid"
)

// Image state contract stored in artists/releases:
//   - image IS NOT NULL: resolved (image_source holds the source URL or ImageSourceUserUpload)
//   - image IS NULL AND image_source IS NULL: pending/retryable (lazy fetch when UI requests image)
//   - image IS NULL AND image_source = ImageSourceUnavailable: permanently unavailable until metadata changes
const (
	ImageSourceUserUpload  = "User Upload"
	ImageSourceUnavailable = "NA"
)

var ErrImageLookupConflict = errors.New("image state or metadata changed during lookup")

// BuildArtistImageList builds API image URLs reflecting the artist's DB image state.
func BuildArtistImageList(artistID int32, imageID *uuid.UUID, imageSource string) models.ImageList {
	return buildImageList("artist", artistID, imageID, imageSource)
}

// BuildAlbumImageList builds API image URLs reflecting the album's DB image state.
func BuildAlbumImageList(albumID int32, imageID *uuid.UUID, imageSource string) models.ImageList {
	return buildImageList("album", albumID, imageID, imageSource)
}

func buildImageList(kind string, entityID int32, imageID *uuid.UUID, imageSource string) models.ImageList {
	var prefix string
	switch {
	case imageID != nil && *imageID != uuid.Nil:
		prefix = "/image/" + imageID.String()
	case imageSource == ImageSourceUnavailable || entityID <= 0:
		prefix = "/image/placeholder"
	default:
		prefix = fmt.Sprintf("/image/%s/%d", kind, entityID)
	}
	return models.ImageList{
		XS:     fmt.Sprintf("%s/%s.webp", prefix, imagecache.ImageSizeXS),
		Small:  fmt.Sprintf("%s/%s.webp", prefix, imagecache.ImageSizeSmall),
		Medium: fmt.Sprintf("%s/%s.webp", prefix, imagecache.ImageSizeMedium),
		Large:  fmt.Sprintf("%s/%s.webp", prefix, imagecache.ImageSizeLarge),
		XL:     fmt.Sprintf("%s/%s.webp", prefix, imagecache.ImageSizeXL),
	}
}

// ParseImageIDFromURL extracts the UUID from /image/{uuid}/{size}.webp URLs.
// Returns nil for placeholder or pending entity URLs.
func ParseImageIDFromURL(link string) *uuid.UUID {
	ss := strings.Split(link, "/")
	if len(ss) != 4 || ss[1] != "image" {
		return nil
	}
	parsed, err := uuid.Parse(ss[2])
	if err != nil || parsed == uuid.Nil {
		return nil
	}
	return &parsed
}

// fetchAndCache enforces the single invariant: never return a non-nil image UUID unless download succeeded.
// Definitive misses return ImageSourceUnavailable ("NA"); transient errors leave image_source empty (NULL).
func fetchAndCache(ctx context.Context, skip bool, entity string, fetchFn func(context.Context) (string, error)) (uuid.UUID, string, error) {
	if skip {
		return uuid.Nil, "", nil
	}
	l := logger.FromContext(ctx)
	imgURL, err := fetchFn(ctx)
	if err != nil {
		if errors.Is(err, images.ErrNoProviders) {
			l.Debug().Str("entity", entity).Msg("No image providers enabled; leaving pending")
			return uuid.Nil, "", err
		}
		if errors.Is(err, images.ErrNotFound) {
			l.Debug().Err(err).Str("entity", entity).Msg("No image found; marking NA")
			return uuid.Nil, ImageSourceUnavailable, err
		}
		l.Debug().Err(err).Str("entity", entity).Msg("Transient error fetching image; leaving pending")
		return uuid.Nil, "", err
	}
	if imgURL == "" {
		return uuid.Nil, ImageSourceUnavailable, images.ErrNotFound
	}

	imgID := uuid.New()
	if dlErr := imagecache.DownloadImage(ctx, imgID, imgURL); dlErr != nil {
		if errors.Is(dlErr, images.ErrPermanentImageError) {
			l.Warn().Err(dlErr).Str("entity", entity).Str("url", imgURL).Msg("Image URL permanently unavailable; marking NA")
			return uuid.Nil, ImageSourceUnavailable, dlErr
		}
		l.Warn().Err(dlErr).Str("entity", entity).Str("url", imgURL).Msg("Failed to download image; leaving pending")
		return uuid.Nil, "", dlErr
	}
	return imgID, imgURL, nil
}

// FetchAndCacheArtistImage looks up and caches an artist image once.
func FetchAndCacheArtistImage(ctx context.Context, skip bool, opts images.ArtistImageOpts) (uuid.UUID, string, error) {
	return fetchAndCache(ctx, skip, "artist", func(ctx context.Context) (string, error) {
		return images.GetArtistImage(ctx, opts)
	})
}

// FetchAndCacheAlbumImage looks up and caches an album image once.
func FetchAndCacheAlbumImage(ctx context.Context, skip bool, opts images.AlbumImageOpts) (uuid.UUID, string, error) {
	return fetchAndCache(ctx, skip, "album", func(ctx context.Context) (string, error) {
		return images.GetAlbumImage(ctx, opts)
	})
}

// EnsureArtistImage lazily resolves a pending artist image. It re-reads DB state first so
// concurrent/stale callers never re-fetch an already resolved or unavailable artist.
func EnsureArtistImage(ctx context.Context, store db.ArtistStore, artistID int32) (uuid.UUID, string, error) {
	artist, err := store.GetArtistImageLookup(ctx, artistID)
	if err != nil {
		return uuid.Nil, "", err
	}
	if artist.Image != nil && *artist.Image != uuid.Nil {
		return *artist.Image, "", nil
	}
	if artist.ImageSource == ImageSourceUnavailable {
		return uuid.Nil, ImageSourceUnavailable, images.ErrNotFound
	}

	imgID, imgSrc, fetchErr := FetchAndCacheArtistImage(ctx, false, images.ArtistImageOpts{
		Aliases: artist.Aliases,
		MBID:    artist.MBID,
	})
	if imgID != uuid.Nil {
		if err := storeFetchedImage(ctx, imgID, imgSrc, func(ctx context.Context, image uuid.UUID, source string) (bool, error) {
			return store.SaveArtistImageLookup(ctx, artistID, artist.Snapshot, image, source)
		}); err != nil {
			return uuid.Nil, "", err
		}
		return imgID, imgSrc, nil
	}
	if imgSrc == ImageSourceUnavailable {
		saved, err := store.SaveArtistImageLookup(ctx, artistID, artist.Snapshot, uuid.Nil, imgSrc)
		if err != nil {
			return uuid.Nil, "", fmt.Errorf("mark artist image unavailable: %w", err)
		}
		if !saved {
			return uuid.Nil, "", errors.New("artist image state or metadata changed during lookup")
		}
	}
	return uuid.Nil, imgSrc, fetchErr
}

// EnsureAlbumImage lazily resolves a pending album image. It re-reads DB state first so
// concurrent/stale callers never re-fetch an already resolved or unavailable album.
func EnsureAlbumImage(ctx context.Context, store db.AlbumStore, albumID int32) (uuid.UUID, string, error) {
	album, err := store.GetAlbumImageLookup(ctx, albumID)
	if err != nil {
		return uuid.Nil, "", err
	}
	if album.Image != nil && *album.Image != uuid.Nil {
		return *album.Image, "", nil
	}
	if album.ImageSource == ImageSourceUnavailable {
		return uuid.Nil, ImageSourceUnavailable, images.ErrNotFound
	}

	imgID, imgSrc, fetchErr := FetchAndCacheAlbumImage(ctx, false, albumImageOpts(album))
	if imgID != uuid.Nil {
		if err := storeFetchedImage(ctx, imgID, imgSrc, func(ctx context.Context, image uuid.UUID, source string) (bool, error) {
			return store.SaveAlbumImageLookup(ctx, albumID, album.Snapshot, image, source)
		}); err != nil {
			return uuid.Nil, "", err
		}
		return imgID, imgSrc, nil
	}
	if imgSrc == ImageSourceUnavailable {
		saved, err := store.SaveAlbumImageLookup(ctx, albumID, album.Snapshot, uuid.Nil, imgSrc)
		if err != nil {
			return uuid.Nil, "", fmt.Errorf("mark album image unavailable: %w", err)
		}
		if !saved {
			return uuid.Nil, "", ErrImageLookupConflict
		}
	}
	return uuid.Nil, imgSrc, fetchErr
}

func albumImageOpts(album *db.AlbumImageLookup) images.AlbumImageOpts {
	var queryArtists, matchArtists []string
	for _, artist := range album.Artists {
		queryArtists = append(queryArtists, artist.Name)
	}
	matchArtists = append(matchArtists, queryArtists...)
	for _, artist := range album.Artists {
		matchArtists = append(matchArtists, artist.Aliases...)
	}
	matchArtists = utils.UniqueIgnoringCase(matchArtists)

	return images.AlbumImageOpts{
		Artists:      queryArtists,
		MatchArtists: matchArtists,
		Album:        album.Title,
		AlbumAliases: album.Aliases,
		ReleaseMbzID: album.MBID,
	}
}

func RefreshArtistImage(ctx context.Context, store db.ArtistStore, artistID int32) error {
	artist, err := store.GetArtistImageLookup(ctx, artistID)
	if err != nil {
		return err
	}
	image, source, err := FetchAndCacheArtistImage(ctx, false, images.ArtistImageOpts{Aliases: artist.Aliases, MBID: artist.MBID})
	if err != nil {
		return err
	}
	return storeFetchedImage(ctx, image, source, func(ctx context.Context, image uuid.UUID, source string) (bool, error) {
		return store.ReplaceArtistImageLookup(ctx, artistID, artist, image, source)
	})
}

func RefreshAlbumImage(ctx context.Context, store db.AlbumStore, albumID int32) error {
	album, err := store.GetAlbumImageLookup(ctx, albumID)
	if err != nil {
		return err
	}
	image, source, err := FetchAndCacheAlbumImage(ctx, false, albumImageOpts(album))
	if err != nil {
		return err
	}
	return storeFetchedImage(ctx, image, source, func(ctx context.Context, image uuid.UUID, source string) (bool, error) {
		return store.ReplaceAlbumImageLookup(ctx, albumID, album, image, source)
	})
}

func storeFetchedImage(ctx context.Context, image uuid.UUID, source string, save func(context.Context, uuid.UUID, string) (bool, error)) error {
	saved, err := save(ctx, image, source)
	if err == nil && saved {
		return nil
	}
	if err == nil {
		err = ErrImageLookupConflict
	}
	if cleanupErr := imagecache.DeleteImage(image); cleanupErr != nil {
		return errors.Join(err, cleanupErr)
	}
	return err
}

// PruneOrphanedImages deletes cached image folders not associated with any artist or album.
func PruneOrphanedImages(ctx context.Context, store db.ImageStore) error {
	l := logger.FromContext(ctx)
	count := 0
	memo := make(map[uuid.UUID]bool)

	imagecache.ForEachCachedImageID(func(imageID uuid.UUID) {
		var err error
		exists, seen := memo[imageID]
		if !seen {
			exists, err = store.ImageHasAssociation(ctx, imageID)
			if err != nil {
				l.Err(err).Msgf("PruneOrphanedImages: Failed to query image association for image with ID %s", imageID.String())
			}
			memo[imageID] = exists
		}

		if !exists {
			if err := imagecache.DeleteImage(imageID); err != nil {
				l.Err(err).Msgf("PruneOrphanedImages: Failed to delete image with ID %s", imageID.String())
			}
			l.Debug().Msgf("PruneOrphanedImages: Purged image with ID '%s'", imageID.String())
			count++
		}
	})

	l.Info().Msgf("PruneOrphanedImages: Purged %d images", count)
	return nil
}

func MigrateImageCache(ctx context.Context, store db.ImageStore) error {
	l := logger.FromContext(ctx)
	cacheDir := path.Join(cfg.ConfigDir(), imagecache.ImageCacheDir)

	legacyLargeDir := path.Join(cacheDir, "large")
	if _, err := os.Stat(legacyLargeDir); os.IsNotExist(err) {
		return nil // nothing to migrate
	}

	uploadedImages, err := store.GetUserUploadedImageIDs(ctx)
	if err != nil {
		return fmt.Errorf("MigrateImageCache: failed to fetch uploaded image IDs: %w", err)
	}

	l.Debug().Msgf("MigrateImageCache: %d user uploaded images must be migrated", len(uploadedImages))
	l.Debug().Any("UUIDs", uploadedImages).Msg("Image IDs to be migrated")

	count := 0

	migrated := make(map[uuid.UUID]bool, len(uploadedImages))
	for _, id := range uploadedImages {
		migrated[id] = false
	}

	dirs := []string{"full", "large", "medium", "small"}

	for _, dir := range dirs {
		dirPath := path.Join(cacheDir, dir)
		entries, err := os.ReadDir(dirPath)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("MigrateImageCache: failed to read directory %s: %w", dirPath, err)
		}

		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}

			filename := entry.Name()
			filePath := path.Join(dirPath, entry.Name())

			if filename == "default_img" {
				if err := os.Remove(filePath); err != nil {
					l.Err(err).Msgf("MigrateImageCache: failed to remove default_img file %s", filePath)
				}
				continue
			}

			imageid, err := uuid.Parse(filename)
			if err != nil {
				l.Err(err).Msgf("MigrateImageCache: found non-uuid filename '%s', this must be removed manually", filePath)
			}

			alreadyMigrated, isUploaded := migrated[imageid]
			if isUploaded && !alreadyMigrated {
				destPath := imagecache.BuildImagePath(imageid, imagecache.ImageSizeSource)
				if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
					l.Err(err).Msgf("MigrateImageCache: failed to create destination dir for %s", destPath)
				} else if err := os.Rename(filePath, destPath); err != nil {
					l.Err(err).Msgf("MigrateImageCache: failed to migrate image %s to %s", filePath, destPath)
				} else {
					migrated[imageid] = true
					count++
				}
			} else {
				if err := os.Remove(filePath); err != nil {
					l.Err(err).Msgf("MigrateImageCache: failed to remove file %s", filePath)
				}
			}
		}
	}

	for _, dir := range dirs {
		dirPath := path.Join(cacheDir, dir)
		if err := os.Remove(dirPath); err != nil && !os.IsNotExist(err) {
			l.Err(err).Msgf("MigrateImageCache: failed to remove directory %s, it must be removed manually", dirPath)
		}
	}

	l.Info().Msgf("MigrateImageCache: %d user uploaded images were migrated", count)

	return nil
}
