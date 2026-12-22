package sqlite_test

import (
	"context"
	"testing"

	"github.com/gabehf/koito/internal/catalog"
	"github.com/gabehf/koito/internal/db"
	"github.com/gabehf/koito/internal/db/sqlite"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetImageSourceSentinels(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.NewInMemory()
	require.NoError(t, err)
	defer store.Close(ctx)

	_, err = store.GetImageSource(ctx, uuid.New())
	assert.ErrorIs(t, err, db.ErrNotFound)

	uploadID := uuid.New()
	_, err = store.SaveArtist(ctx, db.SaveArtistOpts{
		Name:     "Uploaded",
		Image:    uploadID,
		ImageSrc: catalog.ImageSourceUserUpload,
	})
	require.NoError(t, err)
	_, err = store.GetImageSource(ctx, uploadID)
	assert.ErrorIs(t, err, db.ErrNotFound)

	urlID := uuid.New()
	_, err = store.SaveArtist(ctx, db.SaveArtistOpts{
		Name:     "Remote",
		Image:    urlID,
		ImageSrc: "https://cdn.example/img.jpg",
	})
	require.NoError(t, err)
	src, err := store.GetImageSource(ctx, urlID)
	require.NoError(t, err)
	assert.Equal(t, "https://cdn.example/img.jpg", src)
}

func TestResetUnavailableImageOnMetadataUpdates(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.NewInMemory()
	require.NoError(t, err)
	defer store.Close(ctx)

	artist, err := store.SaveArtist(ctx, db.SaveArtistOpts{Name: "Artist A"})
	require.NoError(t, err)
	require.NoError(t, store.MarkArtistImageUnavailable(ctx, artist.ID))

	a, err := store.GetArtist(ctx, db.GetArtistOpts{ID: artist.ID})
	require.NoError(t, err)
	assert.Contains(t, a.Image.Small, "/image/placeholder/")

	// Duplicate alias must NOT reset 'NA'.
	require.NoError(t, store.SaveArtistAliases(ctx, artist.ID, []string{"Artist A"}, "Manual"))
	a, err = store.GetArtist(ctx, db.GetArtistOpts{ID: artist.ID})
	require.NoError(t, err)
	assert.Contains(t, a.Image.Small, "/image/placeholder/")

	// New alias resets 'NA' -> NULL.
	require.NoError(t, store.SaveArtistAliases(ctx, artist.ID, []string{"Artist A Alt"}, "Manual"))
	a, err = store.GetArtist(ctx, db.GetArtistOpts{ID: artist.ID})
	require.NoError(t, err)
	assert.Contains(t, a.Image.Small, "/image/artist/")

	// Mark 'NA' again, then MBID update resets it.
	require.NoError(t, store.MarkArtistImageUnavailable(ctx, artist.ID))
	require.NoError(t, store.UpdateArtist(ctx, db.UpdateArtistOpts{ID: artist.ID, MusicBrainzID: uuid.New()}))
	a, err = store.GetArtist(ctx, db.GetArtistOpts{ID: artist.ID})
	require.NoError(t, err)
	assert.Contains(t, a.Image.Small, "/image/artist/")

	// Album 'NA' reset on various_artists toggle and primary artist change.
	artist2, err := store.SaveArtist(ctx, db.SaveArtistOpts{Name: "Artist B"})
	require.NoError(t, err)
	album, err := store.SaveAlbum(ctx, db.SaveAlbumOpts{Title: "Album X", ArtistIDs: []int32{artist.ID, artist2.ID}})
	require.NoError(t, err)
	require.NoError(t, store.MarkAlbumImageUnavailable(ctx, album.ID))
	require.NoError(t, store.UpdateAlbum(ctx, db.UpdateAlbumOpts{
		ID:                   album.ID,
		VariousArtistsUpdate: true,
		VariousArtistsValue:  true,
	}))
	al, err := store.GetAlbum(ctx, db.GetAlbumOpts{ID: album.ID})
	require.NoError(t, err)
	assert.Contains(t, al.Image.Small, "/image/album/")

	require.NoError(t, store.MarkAlbumImageUnavailable(ctx, album.ID))
	require.NoError(t, store.SetPrimaryAlbumArtist(ctx, album.ID, artist2.ID, true))
	al, err = store.GetAlbum(ctx, db.GetAlbumOpts{ID: album.ID})
	require.NoError(t, err)
	assert.Contains(t, al.Image.Small, "/image/album/")

	// Resolved image must NEVER be overwritten by MarkArtistImageUnavailable.
	resolvedID := uuid.New()
	resolved, err := store.SaveArtist(ctx, db.SaveArtistOpts{
		Name:     "Resolved Artist",
		Image:    resolvedID,
		ImageSrc: "https://cdn.example/resolved.jpg",
	})
	require.NoError(t, err)
	require.NoError(t, store.MarkArtistImageUnavailable(ctx, resolved.ID))
	got, err := store.GetArtist(ctx, db.GetArtistOpts{ID: resolved.ID})
	require.NoError(t, err)
	assert.Contains(t, got.Image.Small, "/image/"+resolvedID.String()+"/")
}

func TestMergeAlbumsDoesNotDeadlockOnSingleConn(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.NewInMemory()
	require.NoError(t, err)
	defer store.Close(ctx)

	a1, err := store.SaveArtist(ctx, db.SaveArtistOpts{Name: "Artist 1"})
	require.NoError(t, err)
	u, err := store.SaveUser(ctx, db.SaveUserOpts{Username: "tester", Password: "password123", Role: "admin"})
	require.NoError(t, err)
	from, err := store.SaveAlbum(ctx, db.SaveAlbumOpts{Title: "From", ArtistIDs: []int32{a1.ID}})
	require.NoError(t, err)
	to, err := store.SaveAlbum(ctx, db.SaveAlbumOpts{Title: "To", ArtistIDs: []int32{a1.ID}})
	require.NoError(t, err)
	tr, err := store.SaveTrack(ctx, db.SaveTrackOpts{Title: "Track 1", AlbumID: to.ID, ArtistIDs: []int32{a1.ID}})
	require.NoError(t, err)
	require.NoError(t, store.SaveListen(ctx, db.SaveListenOpts{TrackID: tr.ID, UserID: u.ID}))
	require.NoError(t, store.MarkAlbumImageUnavailable(ctx, to.ID))

	require.NoError(t, store.MergeAlbums(ctx, from.ID, to.ID, true))
	merged, err := store.GetAlbum(ctx, db.GetAlbumOpts{ID: to.ID})
	require.NoError(t, err)
	assert.Contains(t, merged.Image.Small, "/image/album/")
}
