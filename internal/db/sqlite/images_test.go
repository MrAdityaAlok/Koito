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

func TestImageStateMatchesEntityImages(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.NewInMemory()
	require.NoError(t, err)
	defer store.Close(ctx)
	for _, tc := range []struct {
		name   string
		image  uuid.UUID
		source string
	}{
		{"pending", uuid.Nil, ""},
		{"unavailable", uuid.Nil, catalog.ImageSourceUnavailable},
		{"resolved", uuid.New(), "https://example.com/image.jpg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			artist, err := store.SaveArtist(ctx, db.SaveArtistOpts{Name: tc.name, Image: tc.image, ImageSrc: tc.source})
			require.NoError(t, err)
			album, err := store.SaveAlbum(ctx, db.SaveAlbumOpts{
				Title: tc.name, ArtistIDs: []int32{artist.ID}, Image: tc.image, ImageSrc: tc.source,
			})
			require.NoError(t, err)
			artistState, err := store.GetArtistImageState(ctx, artist.ID)
			require.NoError(t, err)
			albumState, err := store.GetAlbumImageState(ctx, album.ID)
			require.NoError(t, err)
			require.Equal(t, artist.Image, catalog.BuildArtistImageList(artist.ID, artistState.Image, artistState.Source))
			require.Equal(t, album.Image, catalog.BuildAlbumImageList(album.ID, albumState.Image, albumState.Source))
		})
	}
}

func TestReplaceImageLookup(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.NewInMemory()
	require.NoError(t, err)
	defer store.Close(ctx)
	oldImage := uuid.New()
	artist, err := store.SaveArtist(ctx, db.SaveArtistOpts{Name: "Artist", Image: oldImage, ImageSrc: catalog.ImageSourceUserUpload})
	require.NoError(t, err)
	album, err := store.SaveAlbum(ctx, db.SaveAlbumOpts{Title: "Album", ArtistIDs: []int32{artist.ID}, Image: oldImage, ImageSrc: catalog.ImageSourceUserUpload})
	require.NoError(t, err)
	artistLookup, err := store.GetArtistImageLookup(ctx, artist.ID)
	require.NoError(t, err)
	albumLookup, err := store.GetAlbumImageLookup(ctx, album.ID)
	require.NoError(t, err)

	artistImage, albumImage := uuid.New(), uuid.New()
	saved, err := store.ReplaceArtistImageLookup(ctx, artist.ID, artistLookup, artistImage, "https://example.com/artist.jpg")
	require.NoError(t, err)
	require.True(t, saved)
	saved, err = store.ReplaceAlbumImageLookup(ctx, album.ID, albumLookup, albumImage, "https://example.com/album.jpg")
	require.NoError(t, err)
	require.True(t, saved)
	saved, err = store.ReplaceArtistImageLookup(ctx, artist.ID, artistLookup, uuid.New(), "https://example.com/stale.jpg")
	require.NoError(t, err)
	require.False(t, saved)
	saved, err = store.ReplaceAlbumImageLookup(ctx, album.ID, albumLookup, uuid.New(), "https://example.com/stale.jpg")
	require.NoError(t, err)
	require.False(t, saved)

	artistLookup, err = store.GetArtistImageLookup(ctx, artist.ID)
	require.NoError(t, err)
	albumLookup, err = store.GetAlbumImageLookup(ctx, album.ID)
	require.NoError(t, err)
	require.NoError(t, store.SaveArtistAliases(ctx, artist.ID, []string{"New name"}, "Manual"))
	saved, err = store.ReplaceArtistImageLookup(ctx, artist.ID, artistLookup, uuid.New(), "https://example.com/stale.jpg")
	require.NoError(t, err)
	require.False(t, saved)
	saved, err = store.ReplaceAlbumImageLookup(ctx, album.ID, albumLookup, uuid.New(), "https://example.com/stale.jpg")
	require.NoError(t, err)
	require.False(t, saved)
	artistState, err := store.GetArtistImageState(ctx, artist.ID)
	require.NoError(t, err)
	albumState, err := store.GetAlbumImageState(ctx, album.ID)
	require.NoError(t, err)
	require.Equal(t, artistImage, *artistState.Image)
	require.Equal(t, albumImage, *albumState.Image)
}

func BenchmarkAlbumImageQueries(b *testing.B) {
	ctx := context.Background()
	store, err := sqlite.NewInMemory()
	require.NoError(b, err)
	defer store.Close(ctx)
	artist, err := store.SaveArtist(ctx, db.SaveArtistOpts{Name: "Artist"})
	require.NoError(b, err)
	album, err := store.SaveAlbum(ctx, db.SaveAlbumOpts{Title: "Album", ArtistIDs: []int32{artist.ID}})
	require.NoError(b, err)
	track, err := store.SaveTrack(ctx, db.SaveTrackOpts{Title: "Track", AlbumID: album.ID, ArtistIDs: []int32{artist.ID}})
	require.NoError(b, err)
	require.NoError(b, store.Exec(`INSERT INTO users (id, username, password) VALUES (1, 'user', 'test')`))
	require.NoError(b, store.Exec(`WITH RECURSIVE n(i) AS (
		VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i < 20000
	) INSERT INTO listens (track_id, listened_at, user_id) SELECT ?, i, 1 FROM n`, track.ID))

	b.Run("full album", func(b *testing.B) {
		for b.Loop() {
			_, err := store.GetAlbum(ctx, db.GetAlbumOpts{ID: album.ID})
			require.NoError(b, err)
		}
	})
	b.Run("image lookup", func(b *testing.B) {
		for b.Loop() {
			_, err := store.GetAlbumImageLookup(ctx, album.ID)
			require.NoError(b, err)
		}
	})
	b.Run("image state", func(b *testing.B) {
		for b.Loop() {
			_, err := store.GetAlbumImageState(ctx, album.ID)
			require.NoError(b, err)
		}
	})
}

func TestImageLookupRejectsStaleMetadata(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		album  bool
		change func(*sqlite.Sqlite, int32, int32) error
	}{
		{"artist alias", false, func(s *sqlite.Sqlite, artist, _ int32) error {
			return s.SaveArtistAliases(ctx, artist, []string{"New artist alias"}, "Manual")
		}},
		{"artist MBID", false, func(s *sqlite.Sqlite, artist, _ int32) error {
			return s.UpdateArtist(ctx, db.UpdateArtistOpts{ID: artist, MusicBrainzID: uuid.New()})
		}},
		{"album alias", true, func(s *sqlite.Sqlite, _, album int32) error {
			return s.SaveAlbumAliases(ctx, album, []string{"New album alias"}, "Manual")
		}},
		{"album MBID", true, func(s *sqlite.Sqlite, _, album int32) error {
			return s.UpdateAlbum(ctx, db.UpdateAlbumOpts{ID: album, MusicBrainzID: uuid.New()})
		}},
		{"album artist alias", true, func(s *sqlite.Sqlite, artist, _ int32) error {
			return s.SaveArtistAliases(ctx, artist, []string{"New artist alias"}, "Manual")
		}},
		{"album artist primary name", true, func(s *sqlite.Sqlite, artist, _ int32) error {
			return s.SetPrimaryArtistAlias(ctx, artist, "New artist name")
		}},
	} {
		for _, unavailable := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: "/image", true: "/miss"}[unavailable], func(t *testing.T) {
				store, err := sqlite.NewInMemory()
				require.NoError(t, err)
				defer store.Close(ctx)
				artist, err := store.SaveArtist(ctx, db.SaveArtistOpts{Name: "Artist", Aliases: []string{"New artist name"}})
				require.NoError(t, err)
				album, err := store.SaveAlbum(ctx, db.SaveAlbumOpts{Title: "Album", ArtistIDs: []int32{artist.ID}})
				require.NoError(t, err)

				var snapshot string
				var save func(string, uuid.UUID, string) (bool, error)
				if tc.album {
					lookup, err := store.GetAlbumImageLookup(ctx, album.ID)
					require.NoError(t, err)
					require.Equal(t, "Album", lookup.Title)
					require.Equal(t, []string{"Album"}, lookup.Aliases)
					require.Equal(t, []db.AlbumImageArtist{{Name: "Artist", Aliases: []string{"Artist", "New artist name"}}}, lookup.Artists)
					snapshot = lookup.Snapshot
					save = func(snapshot string, image uuid.UUID, source string) (bool, error) {
						return store.SaveAlbumImageLookup(ctx, album.ID, snapshot, image, source)
					}
				} else {
					lookup, err := store.GetArtistImageLookup(ctx, artist.ID)
					require.NoError(t, err)
					require.Equal(t, []string{"Artist", "New artist name"}, lookup.Aliases)
					snapshot = lookup.Snapshot
					save = func(snapshot string, image uuid.UUID, source string) (bool, error) {
						return store.SaveArtistImageLookup(ctx, artist.ID, snapshot, image, source)
					}
				}
				require.NoError(t, tc.change(store, artist.ID, album.ID))
				image, source := uuid.New(), "https://example.com/image.jpg"
				if unavailable {
					image, source = uuid.Nil, catalog.ImageSourceUnavailable
				}
				saved, err := save(snapshot, image, source)
				require.NoError(t, err)
				require.False(t, saved)
				if tc.album {
					lookup, err := store.GetAlbumImageLookup(ctx, album.ID)
					require.NoError(t, err)
					require.Nil(t, lookup.Image)
					require.Empty(t, lookup.ImageSource)
					snapshot = lookup.Snapshot
				} else {
					lookup, err := store.GetArtistImageLookup(ctx, artist.ID)
					require.NoError(t, err)
					require.Nil(t, lookup.Image)
					require.Empty(t, lookup.ImageSource)
					snapshot = lookup.Snapshot
				}
				saved, err = save(snapshot, image, source)
				require.NoError(t, err)
				require.True(t, saved)
			})
		}
	}
}

func TestImageLookupPreservesAliasOrder(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.NewInMemory()
	require.NoError(t, err)
	defer store.Close(ctx)
	artist, err := store.SaveArtist(ctx, db.SaveArtistOpts{Name: "Z Artist", Aliases: []string{"A Artist"}})
	require.NoError(t, err)
	album, err := store.SaveAlbum(ctx, db.SaveAlbumOpts{Title: "Z Album", Aliases: []string{"A Album"}, ArtistIDs: []int32{artist.ID}})
	require.NoError(t, err)
	artistAliases, err := store.GetAllArtistAliases(ctx, artist.ID)
	require.NoError(t, err)
	albumAliases, err := store.GetAllAlbumAliases(ctx, album.ID)
	require.NoError(t, err)
	artistLookup, err := store.GetArtistImageLookup(ctx, artist.ID)
	require.NoError(t, err)
	albumLookup, err := store.GetAlbumImageLookup(ctx, album.ID)
	require.NoError(t, err)
	require.Len(t, artistAliases, 2)
	require.Len(t, albumAliases, 2)
	require.Len(t, albumLookup.Artists, 1)
	require.Equal(t, []string{artistAliases[0].Alias, artistAliases[1].Alias}, artistLookup.Aliases)
	require.Equal(t, []string{albumAliases[0].Alias, albumAliases[1].Alias}, albumLookup.Aliases)
	require.Equal(t, artistLookup.Aliases, albumLookup.Artists[0].Aliases)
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
