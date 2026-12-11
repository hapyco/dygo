package permissions

import (
	"context"
	"fmt"

	"github.com/hapyco/dygo/pkg/dygo"
)

// CheckReadMany evaluates metadata read grants in one database round trip.
// Record-level conditions remain enforced by the Record runtime.
func (c Checker) CheckReadMany(ctx context.Context, actor dygo.Actor, resources []dygo.Resource) ([]bool, error) {
	allowed := make([]bool, len(resources))
	kinds, apps, names := make([]string, len(resources)), make([]string, len(resources)), make([]string, len(resources))
	for i, resource := range resources {
		_, normalized, err := normalizeRequest(Request{Actor: actor, Resource: resource, Action: ActionRead})
		if err != nil {
			return nil, err
		}
		kinds[i], apps[i], names[i] = string(normalized.Kind), normalized.App, normalized.Name
		allowed[i] = actor.Administrator
	}
	if actor.Administrator || len(resources) == 0 {
		return allowed, nil
	}
	if c.queryer == nil {
		return nil, permissionError(ErrorInternal, "permission queryer is required", nil, nil)
	}
	const target = `(
  (q.kind = 'entity' AND (
    (q.app = '' AND e.slug = q.name) OR
    (q.app <> '' AND a.name = q.app AND e.key = q.name)
  )) OR
  (q.kind = 'page' AND pa.name = q.app AND pg.key = q.name AND COALESCE(pg.retired, false) = false)
)`
	grant := fmt.Sprintf(userGrantExistsSQL, target, `COALESCE(p."read", false) = true`)
	query := "SELECT ARRAY(SELECT " + grant + `
 FROM unnest($2::text[], $3::text[], $4::text[]) WITH ORDINALITY q(kind, app, name, ord)
 ORDER BY q.ord)`
	err := c.queryer.QueryRow(ctx, query, actor.UserID, kinds, apps, names).Scan(&allowed)
	if err != nil {
		return nil, permissionError(ErrorInternal, "permission check failed", nil, err)
	}
	return allowed, nil
}
