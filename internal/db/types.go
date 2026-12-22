package db

import (
	"time"

	"github.com/gabehf/koito/internal/models"
	"github.com/google/uuid"
)

type InformationSource string

type ImageState struct {
	Image  *uuid.UUID
	Source string
}

type ArtistImageLookup struct {
	Image       *uuid.UUID
	ImageSource string
	MBID        *uuid.UUID `json:"mbid"`
	Aliases     []string   `json:"aliases"`
	Snapshot    string
}

type AlbumImageArtist struct {
	Name    string   `json:"name"`
	Aliases []string `json:"aliases"`
}

type AlbumImageLookup struct {
	Image       *uuid.UUID
	ImageSource string
	MBID        *uuid.UUID         `json:"mbid"`
	Title       string             `json:"title"`
	Aliases     []string           `json:"aliases"`
	Artists     []AlbumImageArtist `json:"artists"`
	Snapshot    string
}

const (
	InformationSourceInferred     InformationSource = "Inferred"
	InformationSourceMusicBrainz  InformationSource = "MusicBrainz"
	InformationSourceUserProvided InformationSource = "User"
)

type ListenActivityItem struct {
	Start   time.Time `json:"start_time"`
	Listens int64     `json:"listens"`
}

type PaginatedResponse[T any] struct {
	Items        []T   `json:"items"`
	TotalCount   int64 `json:"total_record_count"`
	ItemsPerPage int32 `json:"items_per_page"`
	HasNextPage  bool  `json:"has_next_page"`
	CurrentPage  int32 `json:"current_page"`
}

type RankedItem[T any] struct {
	Item T     `json:"item"`
	Rank int64 `json:"rank"`
}

type ExportItem struct {
	ListenedAt         time.Time
	DurationPlayed     *int32
	UserID             int32
	Client             *string
	TrackID            int32
	TrackMbid          *uuid.UUID
	TrackDuration      int32
	TrackAliases       []models.Alias
	ReleaseID          int32
	ReleaseMbid        *uuid.UUID
	ReleaseImage       *uuid.UUID
	ReleaseImageSource string
	VariousArtists     bool
	ReleaseAliases     []models.Alias
	Artists            []models.ArtistWithFullAliases
}

type InterestBucket struct {
	BucketStart time.Time `json:"bucket_start"`
	BucketEnd   time.Time `json:"bucket_end"`
	ListenCount int64     `json:"listen_count"`
}
