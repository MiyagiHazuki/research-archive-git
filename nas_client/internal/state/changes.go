package state

import "context"

// Changes lists up to 1,000 paths in total, omitting the root Tree.
type Changes struct {
	Added     []string `json:"added"`
	Modified  []string `json:"modified"`
	Deleted   []string `json:"deleted"`
	Truncated bool     `json:"truncated"`
}

const maxChanges = 1000

// Changes compares staged and baseline IDs. Both sides of UNION ALL walk
// path indexes, so even a large workspace needs no in-memory path map.
func (s *Store) Changes(ctx context.Context) (Changes, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.path AS path, CASE WHEN b.id IS NULL THEN 'A' ELSE 'M' END
		FROM paths p LEFT JOIN base_paths b ON b.path = p.path
		WHERE p.path <> '.' AND p.id IS NOT b.id
		UNION ALL
		SELECT b.path AS path, 'D'
		FROM base_paths b LEFT JOIN paths p ON p.path = b.path
		WHERE b.path <> '.' AND p.id IS NULL
		ORDER BY path LIMIT ?`, maxChanges+1)
	if err != nil {
		return Changes{}, err
	}
	defer rows.Close()
	out := Changes{Added: []string{}, Modified: []string{}, Deleted: []string{}}
	for n := 0; rows.Next(); n++ {
		if n == maxChanges {
			out.Truncated = true
			break
		}
		var path, kind string
		if err := rows.Scan(&path, &kind); err != nil {
			return Changes{}, err
		}
		switch kind {
		case "A":
			out.Added = append(out.Added, path)
		case "M":
			out.Modified = append(out.Modified, path)
		case "D":
			out.Deleted = append(out.Deleted, path)
		}
	}
	return out, rows.Err()
}
