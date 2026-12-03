package storage

import "context"

// Store is the framework boundary for developer-selected databases. lazygram
// does not ship a database or persist application records itself.
type Store interface {
	Get(context.Context, string, []byte) ([]byte, error)
	Put(context.Context, string, []byte) error
	Delete(context.Context, string) error
	Close() error
}
