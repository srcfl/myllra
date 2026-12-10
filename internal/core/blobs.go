package core

// Where the bytes of attachments are kept. SPEC.md, "Attachments": the server seals each file
// before it hands it to a BlobStore, so a store only ever holds ciphertext.

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/db"
)

// ErrNoBlob is what BlobStore.Get answers for an attachment whose bytes it does not hold.
var ErrNoBlob = errors.New("no stored bytes for this attachment")

// BlobStore keeps the sealed bytes of attachments, one blob per attachment id. A blob is written
// once and never changed; Delete takes it away when its attachment is removed.
//
// Put and Delete run inside the transaction that writes the attachment's row, and q is that
// transaction; Get gets the pool. A store in the database writes with q, so the bytes and the
// row commit or roll back together. A store elsewhere, such as an object store, may ignore q:
// it then keeps bytes no row names when the transaction rolls back after Put, and a sweep has
// to take those away.
type BlobStore interface {
	Put(ctx context.Context, q db.Querier, id int64, sealed []byte) error
	// Get answers ErrNoBlob when the store holds no bytes for id.
	Get(ctx context.Context, q db.Querier, id int64) ([]byte, error)
	// Delete takes id's bytes away; bytes that are already gone are no error.
	Delete(ctx context.Context, q db.Querier, id int64) error
}

// PostgresBlobs is the BlobStore every server uses unless it is given another: the table
// attachment_blobs, beside the attachments' rows in the same database. It needs nothing more
// to run and back up than the database itself; a file is at most MYLLRA_ATTACHMENT_MAX_BYTES.
type PostgresBlobs struct{}

var _ BlobStore = PostgresBlobs{}

func (PostgresBlobs) Put(ctx context.Context, q db.Querier, id int64, sealed []byte) error {
	if _, err := q.Exec(ctx, "insert into attachment_blobs (attachment_id, data) values ($1, $2)", id, sealed); err != nil {
		return fmt.Errorf("store the bytes of attachment %d: %w", id, err)
	}
	return nil
}

func (PostgresBlobs) Get(ctx context.Context, q db.Querier, id int64) ([]byte, error) {
	var sealed []byte
	err := q.QueryRow(ctx, "select data from attachment_blobs where attachment_id = $1", id).Scan(&sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNoBlob
	}
	if err != nil {
		return nil, fmt.Errorf("read the bytes of attachment %d: %w", id, err)
	}
	return sealed, nil
}

func (PostgresBlobs) Delete(ctx context.Context, q db.Querier, id int64) error {
	if _, err := q.Exec(ctx, "delete from attachment_blobs where attachment_id = $1", id); err != nil {
		return fmt.Errorf("delete the bytes of attachment %d: %w", id, err)
	}
	return nil
}
