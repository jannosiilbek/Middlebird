package messaging

import (
	"context"
	"database/sql"
	"slices"

	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// PeopleByEmail returns, for each address that belongs to a linked person,
// that person, keyed by the address as given (addresses are matched
// normalised, see NormalizeEmail). Other domains (calendar attendees) use
// it to say who an address is.
func (s *Store) PeopleByEmail(ctx context.Context, emails []string) (map[string]HandlePerson, error) {
	out := map[string]HandlePerson{}
	given := map[string][]string{} // normalised -> as given
	var want []string
	for _, e := range emails {
		n := NormalizeEmail(e)
		if n == "" {
			continue
		}
		if _, ok := given[n]; !ok {
			want = append(want, n)
		}
		if !slices.Contains(given[n], e) {
			given[n] = append(given[n], e)
		}
	}
	if len(want) == 0 {
		return out, nil
	}
	in, args := sqlindex.Placeholders(len(want)), sqlindex.Args(want)
	// #nosec G202 -- only placeholders are concatenated.
	rows, err := s.db.QueryContext(ctx, `SELECT i.value, p.id, p.name, i.handle_id FROM identifiers i
		JOIN person_links l ON l.handle_id = i.handle_id AND l.status IN ('confirmed', 'auto')
		JOIN persons p ON p.id = l.person_id
		WHERE i.kind = 'email' AND i.value IN (`+in+`) ORDER BY l.status = 'confirmed' DESC`, args...)
	err = sqlindex.Each(rows, err, func(r *sql.Rows) error {
		var email string
		var p HandlePerson
		if err := r.Scan(&email, &p.ID, &p.Name, &p.HandleID); err != nil {
			return err
		}
		for _, e := range given[email] {
			if _, ok := out[e]; !ok {
				out[e] = p
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// EmailsOf resolves a person (ID, handle, name, phone, email) like
// ScopeFor and returns them with every email address of their handles.
func (s *Store) EmailsOf(ctx context.Context, person string) (PersonScope, []string, error) {
	sc, err := s.ScopeFor(ctx, person, nil)
	if err != nil || len(sc.Handles) == 0 {
		return sc, nil, err
	}
	in, args := sqlindex.Placeholders(len(sc.Handles)), sqlindex.Args(sc.Handles)
	// #nosec G202 -- only placeholders are concatenated.
	out, err := sqlindex.QueryStrings(ctx, s.db, `SELECT DISTINCT value FROM identifiers WHERE kind = 'email' AND handle_id IN (`+in+`) ORDER BY value`, args...)
	return sc, out, err
}
