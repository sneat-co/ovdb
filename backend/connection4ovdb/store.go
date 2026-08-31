package connection4ovdb

import "context"

// Store is the durable control-plane port. The backing database is selected
// by composition; this contract never requires a particular persistence stack.
type Store interface {
	GetConnection(ctx context.Context, id string) (*Connection, error)
	PutConnection(ctx context.Context, connection *Connection) error
}
