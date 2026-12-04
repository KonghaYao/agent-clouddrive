// Package core provides project-scoped artifacts and versioned libraries.
package core

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5/pgxpool"
	"time"
)

var (
	ErrInvalid   = errors.New("invalid input")
	ErrNotFound  = errors.New("not found")
	ErrConflict  = errors.New("conflict")
	ErrForbidden = errors.New("forbidden")
)

type Actor struct {
	Space string `json:"space"`
	ID    string `json:"id"`
	Write bool   `json:"write"`
}
type Blobs interface {
	Put(context.Context, []byte) (string, error)
	Get(context.Context, string) ([]byte, error)
}
type Store struct {
	db    *pgxpool.Pool
	blobs Blobs
}

func New(db *pgxpool.Pool, b Blobs) *Store { return &Store{db, b} }

type ArtifactInput struct {
	Name       string `json:"name"`
	Data       []byte `json:"data"`
	Session    string `json:"session"`
	Task       string `json:"task"`
	TTLSeconds int64  `json:"ttl_seconds"`
}
type Artifact struct {
	ID      string     `json:"id"`
	Name    string     `json:"name"`
	Hash    string     `json:"hash"`
	Author  string     `json:"author"`
	Session string     `json:"session"`
	Task    string     `json:"task"`
	Created time.Time  `json:"created"`
	Expires *time.Time `json:"expires,omitempty"`
}
type Share struct {
	Token   string    `json:"token"`
	Expires time.Time `json:"expires"`
}
type WriteInput struct {
	Path        string `json:"path"`
	Data        []byte `json:"data"`
	ArtifactID  string `json:"artifact_id,omitempty"`
	BaseVersion string `json:"base_version,omitempty"`
	RequestID   string `json:"request_id"`
}
type Version struct {
	ID         string    `json:"id"`
	FileID     string    `json:"file_id"`
	Path       string    `json:"path"`
	Hash       string    `json:"hash"`
	Author     string    `json:"author"`
	ArtifactID string    `json:"artifact_id,omitempty"`
	Created    time.Time `json:"created"`
}
type Tree struct {
	Folders []string  `json:"folders"`
	Files   []Version `json:"files"`
}
type Service interface {
	CreateArtifact(context.Context, Actor, ArtifactInput) (Artifact, error)
	ListArtifacts(ctx context.Context, a Actor, session, task string) ([]Artifact, error)
	ReadArtifact(ctx context.Context, a Actor, id string) (Artifact, []byte, error)
	CreateShare(ctx context.Context, a Actor, id string, ttlSeconds int64) (Share, error)
	RevokeShare(ctx context.Context, a Actor, token string) error
	ReadShare(ctx context.Context, token string) (Artifact, []byte, error)
	InitLibrary(context.Context, Actor, []string) error
	Tree(context.Context, Actor) (Tree, error)
	Write(context.Context, Actor, WriteInput) (Version, error)
	History(ctx context.Context, a Actor, fileID string) ([]Version, error)
	ReadVersion(ctx context.Context, a Actor, versionID string) (Version, []byte, error)
	Search(ctx context.Context, a Actor, q string) ([]Version, error)
}

var _ Service = (*Store)(nil)
