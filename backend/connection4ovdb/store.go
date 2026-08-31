package connection4ovdb

import (
	"context"
	"errors"
)

var ErrConnectionNotFound = errors.New("repository connection not found")

// Store is the durable control-plane port. The backing database is selected
// by composition; this contract never requires a particular persistence stack.
type Store interface {
	GetConnection(ctx context.Context, id string) (*Connection, error)
	GetConnectionForSpace(ctx context.Context, applicationID, spaceID string) (*Connection, error)
	EnsureConnection(ctx context.Context, candidate *Connection) (connection *Connection, created bool, err error)
	UpdateConnection(ctx context.Context, id string, update func(connection *Connection) error) (*Connection, error)
}
