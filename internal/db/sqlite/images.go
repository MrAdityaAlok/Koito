package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/gabehf/koito/internal/catalog"
	"github.com/gabehf/koito/internal/db"
	"github.com/google/uuid"
)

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
