package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
)

const (
	opSpaceCreate = "space.create"
	opFileWrite   = "file.write"
)

type requestRecord struct {
	fingerprint string
	operation   string
	spaceID     string
	result      []byte
}

func fingerprint(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		// All fingerprint inputs are composed of JSON-safe values. A failure
		// here is a programming error, not user input.
		panic("acd: cannot fingerprint request: " + err.Error())
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func loadRequest(ctx context.Context, q dbtx, actor, key string) (*requestRecord, error) {
	var r requestRecord
	err := q.QueryRow(ctx, `SELECT fingerprint, operation, space_id, result
		FROM acd.requests WHERE actor_id=$1 AND request_id=$2`, actor, key).
		Scan(&r.fingerprint, &r.operation, &r.spaceID, &r.result)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// replay returns true and decodes the original result when the same actor and
// request key has already committed. A different fingerprint, operation or
// target space is a request conflict. Replay intentionally does not inspect the
// source version or its lifecycle, so a lost response can be retried after the
// source expires. Callers still enforce target authorization before replay.
func replay(ctx context.Context, q dbtx, actor, key, operation, spaceID, fp string, out any) (bool, error) {
	r, err := loadRequest(ctx, q, actor, key)
	if err != nil || r == nil {
		return false, err
	}
	if r.fingerprint != fp || r.operation != operation || r.spaceID != spaceID {
		return false, conflictf(ErrRequestConflict, "request_id was already used with different input")
	}
	if out != nil {
		if err := json.Unmarshal(r.result, out); err != nil {
			return false, temporaryf("stored request result is unavailable")
		}
	}
	return true, nil
}

func lockRequest(ctx context.Context, tx pgx.Tx, actor, key string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "acd:request:"+actor+"\n"+key)
	return err
}

func storeRequest(ctx context.Context, tx pgx.Tx, actor, key, operation, spaceID, fp string, result any) error {
	b, err := json.Marshal(result)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO acd.requests(actor_id,request_id,operation,space_id,fingerprint,result)
		VALUES($1,$2,$3,$4,$5,$6)`, actor, key, operation, spaceID, fp, b)
	if isUniqueViolation(err) {
		return conflictf(ErrRequestConflict, "request_id was committed concurrently")
	}
	return err
}

func isUniqueViolation(err error) bool {
	var pgErr interface{ SQLState() string }
	return errors.As(err, &pgErr) && pgErr.SQLState() == "23505"
}

func isFKViolation(err error) bool {
	var pgErr interface{ SQLState() string }
	return errors.As(err, &pgErr) && pgErr.SQLState() == "23503"
}
