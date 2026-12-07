package mcpevents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
	"golang.org/x/text/cases"
)

type tagNames []string

// An omitted filter is unrestricted. A present but empty filter is an error.
func (n *tagNames) UnmarshalJSON(data []byte) error {
	var names []string
	if err := json.Unmarshal(data, &names); err != nil {
		return err
	}
	if len(names) == 0 {
		return errors.New("tag filter must be a nonempty array of names")
	}
	*n = names
	return nil
}

func tagKey(s string) string { return cases.Fold().String(strings.TrimSpace(s)) }

func (names tagNames) canonical() (tagNames, error) {
	out := slices.Clone(names)
	for i, name := range out {
		out[i] = tagKey(name)
		if out[i] == "" {
			return nil, errors.New("tag names must not be blank")
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// The subscription identity uses the originally requested names so renewal and
// unsubscribe still work after a tag is renamed. Delivery uses the bound IDs.
func (f filters) identityJSON() ([]byte, error) {
	var err error
	if f.ArrivalRules, err = f.Normalize(f.Account); err != nil {
		return nil, err
	}
	if f.IncludeTags, err = f.IncludeTags.canonical(); err != nil {
		return nil, err
	}
	if f.ExcludeTags, err = f.ExcludeTags.canonical(); err != nil {
		return nil, err
	}
	return json.Marshal(f)
}

func (s *Service) resolveTags(ctx context.Context, f filters) (string, string, error) {
	return resolveTags(ctx, s.index, f)
}

func resolveTags(ctx context.Context, index *messaging.Store, f filters) (string, string, error) {
	if len(f.IncludeTags)+len(f.ExcludeTags) == 0 {
		return "[]", "[]", nil
	}
	if !messaging.SupportsMessageTags(f.Account) {
		return "", "", fmt.Errorf("account %q does not support message tag filters", f.Account)
	}
	names, err := email.On(index).LabelNames(ctx, f.Account)
	if err != nil {
		return "", "", err
	}
	for _, id := range email.SystemLabels {
		if _, ok := names[id]; !ok {
			names[id] = id
		}
	}
	idsByName := make(map[string][]string, len(names))
	for id, name := range names {
		key := tagKey(name)
		idsByName[key] = append(idsByName[key], id)
	}
	resolve := func(names tagNames) (string, error) {
		ids := make([]string, 0, len(names))
		for _, name := range names {
			matches := idsByName[tagKey(name)]
			switch len(matches) {
			case 0:
				return "", fmt.Errorf("unknown tag %q in account %q", name, f.Account)
			case 1:
				ids = append(ids, matches[0])
			default:
				return "", fmt.Errorf("ambiguous tag %q in account %q", name, f.Account)
			}
		}
		slices.Sort(ids)
		return sqlindex.JSON(slices.Compact(ids)), nil
	}
	include, err := resolve(f.IncludeTags)
	if err != nil {
		return "", "", err
	}
	exclude, err := resolve(f.ExcludeTags)
	return include, exclude, err
}
