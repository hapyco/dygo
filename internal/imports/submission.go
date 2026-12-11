package imports

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/hapyco/dygo/pkg/dygo"
	"github.com/jackc/pgx/v5"
)

type submission struct {
	scope       string
	fingerprint string
	requestHash string
}

func identifySubmission(userID int64, target dygo.ImportTarget, headers []string, rows []json.RawMessage, key string) submission {
	// Scope both digests to a stable user ID. Never persist the caller's raw key.
	scope := fmt.Sprintf("dygo.import:%d:%s:%s:", userID, target.App, target.Entity)
	id := submission{scope: scope}
	if key = strings.TrimSpace(key); key != "" {
		id.requestHash = fmt.Sprintf("%x", sha256.Sum256([]byte(scope+key)))
	}
	// JSON map keys are sorted. Preserve row order, but ignore CSV quoting,
	// line endings and column order. Include mapped columns even if all cells are blank.
	columns := slices.Clone(headers)
	slices.Sort(columns)
	hash := sha256.New()
	hash.Write([]byte(scope))
	_ = json.NewEncoder(hash).Encode(columns)
	for _, row := range rows {
		hash.Write(row)
	}
	id.fingerprint = hex.EncodeToString(hash.Sum(nil))
	return id
}

func (id submission) previous(ctx context.Context, tx pgx.Tx, records dygo.RecordData, confirmed int64) (dygo.ImportInfo, error) {
	// There is no Record to lock on the first upload. Serialize the check
	// and creation for this user and target without locking unrelated user writes.
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", id.scope); err != nil {
		return dygo.ImportInfo{}, err
	}
	latest := func(field, value string) (dygo.Record, error) {
		page, err := records.List(ctx, coreApp, importEntity, dygo.RecordListParams{
			Limit: 1, Sort: []dygo.RecordSort{{Field: "id", Desc: true}},
			Filters: []dygo.RecordFilter{{Field: field, Operator: "eq", Value: value}},
		})
		if err != nil || len(page.Records) == 0 {
			return nil, err
		}
		return page.Records[0], nil
	}
	if id.requestHash != "" {
		record, err := latest("request-hash", id.requestHash)
		if err != nil {
			return dygo.ImportInfo{}, err
		}
		if record != nil {
			if record["fingerprint"] != id.fingerprint {
				return dygo.ImportInfo{}, dygo.ActionError{Code: "conflict", Message: "This idempotency key was already used for different CSV data."}
			}
			info := importSummary(record)
			info.Replayed = true
			return info, nil
		}
	}
	record, err := latest("fingerprint", id.fingerprint)
	if err != nil {
		return dygo.ImportInfo{}, err
	}
	if record == nil {
		if confirmed != 0 {
			return dygo.ImportInfo{}, dygo.ActionError{Code: "conflict", Message: "The previous Import does not match this upload."}
		}
		return dygo.ImportInfo{}, nil
	}
	info := importSummary(record)
	if confirmed == info.ID {
		return dygo.ImportInfo{}, nil
	}
	info.Duplicate = true
	return info, nil
}
