package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/gabehf/koito/internal/catalog"
	"github.com/gabehf/koito/internal/db"
	"github.com/google/uuid"
)

const artistImageSnapshot = `json_object(
	'mbid', a.musicbrainz_id,
	'aliases', json((SELECT json_group_array(alias) FROM
		(SELECT alias FROM artist_aliases WHERE artist_id = a.id ORDER BY rowid)))
)`

const albumImageSnapshot = `json_object(
	'mbid', r.musicbrainz_id,
	'title', (SELECT title FROM releases_with_title WHERE id = r.id),
	'aliases', json((SELECT json_group_array(alias) FROM
		(SELECT alias FROM release_aliases WHERE release_id = r.id ORDER BY alias))),
	'artists', json((SELECT json_group_array(json_object(
		'name', artist.name,
		'aliases', json((SELECT json_group_array(alias) FROM
			(SELECT alias FROM artist_aliases WHERE artist_id = artist.id ORDER BY rowid)))
	)) FROM (
		SELECT ar.artist_id AS id, awn.name
		FROM artist_releases ar JOIN artists_with_name awn ON awn.id = ar.artist_id
		WHERE ar.release_id = r.id
		ORDER BY ar.is_primary DESC, awn.name, ar.artist_id
	) artist))
)`

func (s *Sqlite) GetArtistImageState(ctx context.Context, id int32) (*db.ImageState, error) {
	return s.getImageState(ctx, "artists_with_name", id)
}

func (s *Sqlite) GetAlbumImageState(ctx context.Context, id int32) (*db.ImageState, error) {
	return s.getImageState(ctx, "releases_with_title", id)
}

func (s *Sqlite) getImageState(ctx context.Context, view string, id int32) (*db.ImageState, error) {
	var image, source sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT image, image_source FROM `+view+` WHERE id = ?`, id).Scan(&image, &source)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("getImageState(%s): %w", view, db.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("getImageState(%s): %w", view, err)
	}
	return &db.ImageState{Image: parseNullableUUID(image), Source: source.String}, nil
}

func (s *Sqlite) GetArtistImageLookup(ctx context.Context, id int32) (*db.ArtistImageLookup, error) {
	var lookup db.ArtistImageLookup
	var image, source sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT a.image, a.image_source, `+artistImageSnapshot+
		` FROM artists_with_name a WHERE a.id = ?`, id).Scan(&image, &source, &lookup.Snapshot)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("GetArtistImageLookup: %w", db.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("GetArtistImageLookup: %w", err)
	}
	if err := json.Unmarshal([]byte(lookup.Snapshot), &lookup); err != nil {
		return nil, fmt.Errorf("GetArtistImageLookup: decode metadata: %w", err)
	}
	lookup.Image = parseNullableUUID(image)
	lookup.ImageSource = source.String
	return &lookup, nil
}

func (s *Sqlite) GetAlbumImageLookup(ctx context.Context, id int32) (*db.AlbumImageLookup, error) {
	var lookup db.AlbumImageLookup
	var image, source sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT r.image, r.image_source, `+albumImageSnapshot+
		` FROM releases_with_title r WHERE r.id = ?`, id).Scan(&image, &source, &lookup.Snapshot)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("GetAlbumImageLookup: %w", db.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("GetAlbumImageLookup: %w", err)
	}
	if err := json.Unmarshal([]byte(lookup.Snapshot), &lookup); err != nil {
		return nil, fmt.Errorf("GetAlbumImageLookup: decode metadata: %w", err)
	}
	lookup.Image = parseNullableUUID(image)
	lookup.ImageSource = source.String
	return &lookup, nil
}

func (s *Sqlite) SaveArtistImageLookup(ctx context.Context, id int32, snapshot string, image uuid.UUID, source string) (bool, error) {
	return s.saveImageLookup(ctx, "artists", "a", artistImageSnapshot, id, snapshot, image, source)
}

func (s *Sqlite) SaveAlbumImageLookup(ctx context.Context, id int32, snapshot string, image uuid.UUID, source string) (bool, error) {
	return s.saveImageLookup(ctx, "releases", "r", albumImageSnapshot, id, snapshot, image, source)
}

func (s *Sqlite) ReplaceArtistImageLookup(ctx context.Context, id int32, lookup *db.ArtistImageLookup, image uuid.UUID, source string) (bool, error) {
	return s.replaceImageLookup(ctx, "artists", "a", artistImageSnapshot, id, lookup.Snapshot, lookup.Image, lookup.ImageSource, image, source)
}

func (s *Sqlite) ReplaceAlbumImageLookup(ctx context.Context, id int32, lookup *db.AlbumImageLookup, image uuid.UUID, source string) (bool, error) {
	return s.replaceImageLookup(ctx, "releases", "r", albumImageSnapshot, id, lookup.Snapshot, lookup.Image, lookup.ImageSource, image, source)
}

func (s *Sqlite) replaceImageLookup(ctx context.Context, table, alias, metadata string, id int32, snapshot string, oldImage *uuid.UUID, oldSource string, image uuid.UUID, source string) (bool, error) {
	if id <= 0 || snapshot == "" || image == uuid.Nil || source == "" || source == catalog.ImageSourceUnavailable {
		return false, errors.New("replaceImageLookup: invalid lookup result")
	}
	query := fmt.Sprintf(`UPDATE %s AS %s SET image = ?, image_source = ?
		WHERE id = ? AND image IS ? AND COALESCE(image_source, '') = ? AND %s = ?`, table, alias, metadata)
	result, err := s.db.ExecContext(ctx, query, image.String(), source, id, nullableUUID(oldImage), oldSource, snapshot)
	if err != nil {
		return false, fmt.Errorf("replaceImageLookup(%s): %w", table, err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("replaceImageLookup(%s): rows affected: %w", table, err)
	}
	return count == 1, nil
}

func (s *Sqlite) saveImageLookup(ctx context.Context, table, alias, metadata string, id int32, snapshot string, image uuid.UUID, source string) (bool, error) {
	if id <= 0 || snapshot == "" || (image == uuid.Nil && source != catalog.ImageSourceUnavailable) ||
		(image != uuid.Nil && (source == "" || source == catalog.ImageSourceUnavailable)) {
		return false, errors.New("saveImageLookup: invalid lookup result")
	}
	query := fmt.Sprintf(`UPDATE %s AS %s SET image = ?, image_source = ?
		WHERE id = ? AND image IS NULL AND image_source IS NULL AND %s = ?`, table, alias, metadata)
	result, err := s.db.ExecContext(ctx, query, nullableUUID(&image), source, id, snapshot)
	if err != nil {
		return false, fmt.Errorf("saveImageLookup(%s): %w", table, err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("saveImageLookup(%s): rows affected: %w", table, err)
	}
	return count == 1, nil
}

func (s *Sqlite) ImageHasAssociation(ctx context.Context, image uuid.UUID) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM artists WHERE image = ?
			UNION ALL
			SELECT 1 FROM releases WHERE image = ?
		)`, image.String(), image.String()).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("ImageHasAssociation: %w", err)
	}
	return exists == 1, nil
}

// GetImageSource returns the downloadable URL for image.
// Returns db.ErrNotFound when no row matches or image_source is NULL, empty, "NA", or "User Upload".
func (s *Sqlite) GetImageSource(ctx context.Context, image uuid.UUID) (string, error) {
	var src sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT image_source FROM artists WHERE image = ?
		UNION ALL
		SELECT image_source FROM releases WHERE image = ?
		LIMIT 1`,
		image.String(), image.String()).Scan(&src)
	if errors.Is(err, sql.ErrNoRows) {
		return "", db.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("GetImageSource: %w", err)
	}
	if !src.Valid || src.String == "" ||
		src.String == catalog.ImageSourceUnavailable ||
		src.String == catalog.ImageSourceUserUpload {
		return "", db.ErrNotFound
	}
	return src.String, nil
}

func (s *Sqlite) SetArtistImageIfPending(ctx context.Context, id int32, image uuid.UUID, source string) (bool, error) {
	return s.setImageIfPending(ctx, "artists", id, image, source)
}

func (s *Sqlite) SetAlbumImageIfPending(ctx context.Context, id int32, image uuid.UUID, source string) (bool, error) {
	return s.setImageIfPending(ctx, "releases", id, image, source)
}

func (s *Sqlite) setImageIfPending(ctx context.Context, table string, id int32, image uuid.UUID, source string) (bool, error) {
	if id <= 0 || image == uuid.Nil || source == "" {
		return false, errors.New("setImageIfPending: invalid image, source, or entity ID")
	}
	query := fmt.Sprintf(`UPDATE %s SET image = ?, image_source = ? WHERE id = ? AND image IS NULL AND image_source IS NULL`, table)
	result, err := s.db.ExecContext(ctx, query, image.String(), source, id)
	if err != nil {
		return false, fmt.Errorf("setImageIfPending(%s): %w", table, err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("setImageIfPending(%s): rows affected: %w", table, err)
	}
	return count == 1, nil
}

// markImageUnavailable sets image_source='NA' only when image IS NULL so resolved images are never overwritten.
func (s *Sqlite) markImageUnavailable(ctx context.Context, table string, id int32) error {
	query := fmt.Sprintf(`UPDATE %s SET image_source = ? WHERE id = ? AND image IS NULL`, table)
	if _, err := s.db.ExecContext(ctx, query, catalog.ImageSourceUnavailable, id); err != nil {
		return fmt.Errorf("markImageUnavailable(%s): %w", table, err)
	}
	return nil
}

// resetUnavailableImageTx flips image_source from 'NA' back to NULL (retryable) inside tx
// after metadata changes that could yield a match. Resolved and user-uploaded images are untouched.
func resetUnavailableImageTx(ctx context.Context, tx *sql.Tx, table string, id int32) error {
	query := fmt.Sprintf(`UPDATE %s SET image_source = NULL WHERE id = ? AND image IS NULL AND image_source = ?`, table)
	if _, err := tx.ExecContext(ctx, query, id, catalog.ImageSourceUnavailable); err != nil {
		return fmt.Errorf("resetUnavailableImageTx(%s): %w", table, err)
	}
	return nil
}

func (s *Sqlite) GetUserUploadedImageIDs(ctx context.Context) ([]uuid.UUID, error) {
	ret := make([]uuid.UUID, 0)
	for _, table := range []string{"artists", "releases"} {
		query := fmt.Sprintf(`SELECT image FROM %s WHERE image_source = ? AND image IS NOT NULL`, table)
		rows, err := s.db.QueryContext(ctx, query, catalog.ImageSourceUserUpload)
		if err != nil {
			return nil, fmt.Errorf("GetUserUploadedImageIDs(%s): %w", table, err)
		}
		for rows.Next() {
			var imgidstr string
			if err := rows.Scan(&imgidstr); err != nil {
				rows.Close()
				return nil, fmt.Errorf("GetUserUploadedImageIDs: rows.Scan: %w", err)
			}
			imgid, err := uuid.Parse(imgidstr)
			if err != nil {
				rows.Close()
				return nil, fmt.Errorf("GetUserUploadedImageIDs: uuid.Parse: %w", err)
			}
			ret = append(ret, imgid)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("GetUserUploadedImageIDs(%s): %w", table, err)
		}
		rows.Close()
	}
	return ret, nil
}
