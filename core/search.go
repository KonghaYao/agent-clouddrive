package core

import (
	"context"
	"strings"
	"unicode/utf8"
)

// Search returns current versions only. Match literal substrings including
// short Chinese queries and SQL wildcard characters.
func (s *Store) Search(ctx context.Context, a Actor, q string) ([]Version, error) {
	if err := checkActor(a, false); err != nil {
		return nil, err
	}
	q = strings.TrimSpace(q)
	if q == "" || len(q) > 512 || !utf8.ValidString(q) || strings.ContainsRune(q, 0) {
		return nil, ErrInvalid
	}
	pattern := "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(q) + "%"
	rows, err := s.db.Query(ctx, `WITH hits AS (
 SELECT id FROM acd_library.files WHERE space=$1 AND lower(path) LIKE lower($2) ESCAPE '!'
 UNION
 SELECT f.id FROM acd_library.versions v JOIN acd_library.files f ON f.space=v.space AND f.head=v.id
 WHERE v.space=$1 AND lower(v.body) LIKE lower($2) ESCAPE '!'
 ) SELECT `+versionColumns+` FROM acd_library.files f JOIN hits h ON h.id=f.id
 JOIN acd_library.versions v ON v.space=f.space AND v.id=f.head WHERE f.space=$1 ORDER BY f.path`, a.Space, pattern)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []Version{}
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, v)
	}
	return result, rows.Err()
}
