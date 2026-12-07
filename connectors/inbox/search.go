package inbox

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// Search modes.
const (
	ModeAuto     = "auto"
	ModeKeyword  = "keyword"
	ModeSemantic = "semantic"
	ModeHybrid   = "hybrid"
)

// fusionDepth is how many hits each list contributes to a fused ranking.
const fusionDepth = 100

// SearchInput is the input of inbox_search.
type SearchInput struct {
	Query  string   `json:"query" jsonschema:"What to look for: words, a name or number, or a question in plain language in any language (who recommended a dentist?). To read everything with someone, newest first, use inbox_get_messages with contact instead."`
	Mode   string   `json:"mode,omitempty" jsonschema:"auto (default): plain-language questions search by meaning; short queries and ones with digits (names, numbers, codes) combine keywords and meaning. keyword: words must occur. semantic: by meaning only. hybrid: both, merged."`
	Spaces []string `json:"spaces,omitempty" jsonschema:"Embedding spaces to search by meaning. Omit for the default spaces."`
	Filters
	IncludeGroups  bool   `json:"include_groups,omitempty" jsonschema:"With contact: also every message in groups they are in."`
	ConversationID string `json:"conversation_id,omitempty" jsonschema:"Only this conversation."`
	FromMe         *bool  `json:"from_me,omitempty" jsonschema:"true: only messages the user sent; false: only messages others sent. Applies exactly to keyword hits; chat windows found by meaning mix both."`
	Limit          int    `json:"limit,omitempty" jsonschema:"Maximum results, 1 to 100. Default 20."`
	connector.Page
}

// Window is the stretch of conversation a result found by meaning covers.
type Window struct {
	FirstMessageID string `json:"first_message_id" jsonschema:"First message of the stretch."`
	LastMessageID  string `json:"last_message_id" jsonschema:"Last message of the stretch."`
	From           string `json:"from" jsonschema:"Time of the first message, RFC 3339."`
	To             string `json:"to" jsonschema:"Time of the last message, RFC 3339."`
}

// SearchResult is one hit of inbox_search.
type SearchResult struct {
	Network          string                `json:"source" jsonschema:"Source of the message, e.g. whatsapp or gmail."`
	ConversationName string                `json:"conversation_name" jsonschema:"Name of the conversation."`
	Message          messaging.MessageInfo `json:"message" jsonschema:"The matching message; for a hit by meaning, the first message of the matching stretch."`
	Snippet          string                `json:"snippet" jsonschema:"Excerpt: keyword hits wrap matched words in ** **; hits by meaning show the matching stretch as Name: text lines."`
	MatchedBy        []string              `json:"matched_by" jsonschema:"keyword, and/or the embedding spaces that found it."`
	Score            float64               `json:"score" jsonschema:"Rank score of the merged ranking (higher is better); only comparable within one call."`
	Window           *Window               `json:"window,omitempty" jsonschema:"For hits by meaning: the stretch of conversation that matched. Read it with inbox_get_messages using after/before around these times."`
}

// SearchOutput is the output of inbox_search.
type SearchOutput struct {
	Contact  *messaging.PersonInfo `json:"contact,omitempty" jsonschema:"The contact the contact filter resolved to."`
	Networks []string              `json:"sources" jsonschema:"Sources that were searched."`
	Mode     string                `json:"mode" jsonschema:"The mode used: keyword, semantic or hybrid."`
	Spaces   []string              `json:"spaces,omitempty" jsonschema:"Embedding spaces that were searched."`
	Note     string                `json:"note,omitempty" jsonschema:"Why the search ran differently than asked, e.g. search by meaning is not available right now."`
	Results  []SearchResult        `json:"results" jsonschema:"Matches, best first (newest first without query words)."`
	connector.NextPage
}

// FindSimilarInput is the input of inbox_find_similar.
type FindSimilarInput struct {
	MessageID      string   `json:"message_id" jsonschema:"A message ID from any search or listing."`
	Space          string   `json:"space,omitempty" jsonschema:"Embedding space to compare in. Omit for the first default space."`
	Networks       []string `json:"sources,omitempty" jsonschema:"Only these sources: whatsapp, telegram, imessage, messenger, linkedin, slack or gmail. Omit for every one your token may read."`
	OtherChatsOnly bool     `json:"other_chats_only,omitempty" jsonschema:"Leave out the message's own conversation, to find the same topic elsewhere."`
	Limit          int      `json:"limit,omitempty" jsonschema:"Maximum results, 1 to 50. Default 10."`
}

// FindSimilarOutput is the output of inbox_find_similar.
type FindSimilarOutput struct {
	Space   string         `json:"space" jsonschema:"The embedding space used."`
	Results []SearchResult `json:"results" jsonschema:"Closest stretches or messages, most similar first."`
}

// spacesHelp describes the built-in embedding spaces for the spaces and
// space fields; an unknown space's error lists the configured ones.
func spacesHelp() string {
	var parts []string
	for _, sp := range messaging.DefaultSpaces() {
		def := ""
		if sp.Default {
			def = ", searched by default"
		}
		parts = append(parts, fmt.Sprintf("%s (%s; one vector per %s%s, e.g. %q)", sp.ID, sp.Title, sp.Unit, def, sp.Examples[0]))
	}
	return "Spaces: " + strings.Join(parts, "; ") + "."
}

func (c *Connector) searchOp(read []string) api.Operation {
	return api.New(api.Spec{
		Name:  "inbox_search",
		Route: "GET /v1/inbox/search",
		Title: "Search all messages",
		Description: "Searches messages on every network at once, by words and by meaning, best first, with network, conversation and an excerpt per hit. " +
			"Ask in plain language in any language (who recommended a dentist?, kus me airsofti mängisime?) or give exact words, names and numbers; mode auto picks: " +
			"plain-language questions search by meaning, short or numeric queries combine keyword and meaning. " +
			"contact limits results to messages with someone across all their linked handles and email; to read everything with them instead, use inbox_get_messages with contact. " +
			"contact, sources, accounts, types, after and before mean the same as in inbox_list_conversations and inbox_get_messages. " +
			"spaces picks embedding spaces (listed in its description). Hits by meaning point at a stretch of chat (window); read around it with inbox_get_messages. " +
			"If the embedding model is not running, it falls back to keyword search and says so in note. Fails if contact matches several contacts equally well; the error lists them. " +
			local + "Results are paged with cursor.",
		Effect: api.Read(false),
		Input: api.Schema[SearchInput](api.Refine(api.Required("query"), api.Bounds("limit", 1, 100, 20), filterSchema(), appendDescription("spaces", spacesHelp()), func(s *jsonschema.Schema) {
			s.Properties["mode"].Enum = []any{ModeAuto, ModeKeyword, ModeSemantic, ModeHybrid}
		})),
		Scope: ScopeRead,
	}, c.search).WithAnyOf(read...)
}

func (c *Connector) similarOp(read []string) api.Operation {
	return api.New(api.Spec{
		Name:  "inbox_find_similar",
		Route: "GET /v1/inbox/similar",
		Title: "Find similar conversations",
		Description: "Given a message, finds the stretches of chat (or single messages, depending on the space) closest to it in meaning, on every network: " +
			"the same topic discussed elsewhere or at another time. Uses the stored vector of the message's stretch, so it is fast. " +
			"Fails if the message is unknown or not embedded yet (new chats are embedded once quiet for 2 minutes). " + local,
		Effect: api.Read(false),
		Input:  api.Schema[FindSimilarInput](api.Refine(api.Bounds("limit", 1, 50, 10), api.Enum("sources", messaging.NetworkOrder...), appendDescription("space", spacesHelp()), api.Required("message_id"))),
		Scope:  ScopeRead,
	}, c.findSimilar).WithAnyOf(read...)
}

// appendDescription adds text to a property's description.
func appendDescription(name, text string) func(*jsonschema.Schema) {
	return func(s *jsonschema.Schema) {
		if p := s.Properties[name]; p != nil {
			p.Description += " " + text
		}
	}
}

var digits = regexp.MustCompile(`\d`)

// looksExact reports whether a query is better served by keywords too:
// short (names, words) or containing digits (numbers, addresses, dates).
// Plain-language questions are searched by meaning only, which tested
// clearly better on the user's chats.
func looksExact(q string) bool {
	return len(strings.Fields(q)) <= 3 || digits.MatchString(q)
}

type fused struct {
	score     float64
	keyword   *messaging.SearchHit
	semantic  *messaging.SemanticHit
	matchedBy []string
}

func (c *Connector) search(ctx context.Context, in SearchInput) (SearchOutput, string, error) {
	s, err := c.ready()
	if err != nil {
		return SearchOutput{}, "", err
	}
	var b strings.Builder
	sc, err := c.resolve(ctx, s, in.Filters, &b)
	if err != nil {
		return SearchOutput{}, "", err
	}
	nets := sc.nets
	if in.ConversationID != "" && !slices.Contains(nets, messaging.NetworkOf(in.ConversationID)) {
		return SearchOutput{}, "", api.PermissionDenied("conversation_id %q is not on a network you may read", in.ConversationID)
	}
	out := SearchOutput{Contact: sc.contactInfo, Networks: nets, Results: []SearchResult{}}

	query := strings.TrimSpace(in.Query)
	if query == "" {
		return SearchOutput{}, "", api.Invalid("give query words or a question; to read everything with someone use inbox_get_messages with contact")
	}
	mode := in.Mode
	switch mode {
	case "", ModeAuto:
		mode = ModeSemantic
		if looksExact(query) {
			mode = ModeHybrid
		}
	case ModeKeyword, ModeSemantic, ModeHybrid:
	default:
		return SearchOutput{}, "", api.Invalid("mode must be auto, keyword, semantic or hybrid, not %q", in.Mode)
	}
	sem := c.semantic()
	spaces := in.Spaces
	if mode != ModeKeyword {
		switch {
		case sem == nil:
			out.Note = "search by meaning is not available (" + strings.TrimPrefix(c.err.Error(), "search by meaning is off: ") + "); used keyword search"
			mode = ModeKeyword
		case len(spaces) == 0:
			spaces = sem.Defaults()
		default:
			for _, id := range spaces {
				if _, err := sem.SpaceByID(id); err != nil {
					return SearchOutput{}, "", err
				}
			}
		}
	}
	out.Mode = mode
	mf := messaging.MessageFilter{Conversations: sc.conversations, ConversationID: in.ConversationID, With: sc.contact, IncludeGroups: in.IncludeGroups,
		FromMe: in.FromMe, Before: sc.before, After: sc.after}
	kq := messaging.SearchQuery{MessageFilter: mf, Query: query, Limit: in.Limit, Cursor: in.Cursor}

	if mode == ModeKeyword {
		return c.keywordOnly(ctx, s, kq, out, &b)
	}

	// Fused: keyword and every space, merged by reciprocal rank.
	pos, err := sqlindex.DecodeCursor(in.Cursor)
	if err != nil {
		return SearchOutput{}, "", connector.CursorError(err, sqlindex.ErrBadCursor)
	}
	cur := pos.O
	n := in.Limit
	if n <= 0 {
		n = 20
	}
	items := map[string]*fused{}
	var order []string
	add := func(key string, rank int, weight float64, by string) *fused {
		f := items[key]
		if f == nil {
			f = &fused{}
			items[key] = f
			order = append(order, key)
		}
		f.score += weight / float64(60+rank+1)
		if !slices.Contains(f.matchedBy, by) {
			f.matchedBy = append(f.matchedBy, by)
		}
		return f
	}
	// The first window space anchors keyword hits to the stretch they are in.
	anchor := ""
	for _, id := range spaces {
		if sp, ok := sem.Space(id); ok && sp.Unit == messaging.UnitWindow {
			anchor = id
			break
		}
	}
	for _, id := range spaces {
		hits, err := sem.Search(ctx, id, messaging.SemanticQuery{MessageFilter: mf, Text: query, K: fusionDepth})
		if err != nil {
			out.Note = "search by meaning failed (" + err.Error() + "); used keyword search"
			out.Mode = ModeKeyword
			kq.Cursor = in.Cursor
			return c.keywordOnly(ctx, s, kq, out, &b)
		}
		for r, h := range hits {
			key := h.ItemID
			if !strings.HasPrefix(key, "w:") && anchor != "" {
				// A message item carries its message's conversation and time.
				if w := sem.ContainingItem(anchor, h.ConversationID, h.First.UnixMilli()); w != "" {
					key = w
				}
			}
			f := add(key, r, 1, id)
			if f.semantic == nil {
				hh := h
				f.semantic = &hh
			}
		}
	}
	out.Spaces = spaces
	if mode == ModeHybrid {
		kq.Limit, kq.Cursor = fusionDepth, ""
		hits, _, err := s.Search(ctx, kq)
		if err != nil && !errors.Is(err, messaging.ErrEmptySearch) {
			return SearchOutput{}, "", err
		}
		for r, h := range hits {
			key := "msg:" + h.Message.ID
			if anchor != "" {
				if w := sem.ContainingItem(anchor, h.Message.ConversationID, h.Message.Timestamp.UnixMilli()); w != "" {
					key = w
				}
			}
			f := add(key, r, 1, "keyword")
			if f.keyword == nil {
				hh := h
				f.keyword = &hh
			}
		}
	}
	list := make([]*fused, 0, len(order))
	for _, k := range order {
		list = append(list, items[k])
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].score > list[j].score })
	if cur >= len(list) {
		list = nil
	} else {
		list = list[cur:]
	}
	if len(list) > n {
		list = list[:n]
		out.NextCursor = sqlindex.Cursor{O: cur + n}.Encode()
	}
	for _, f := range list {
		r, err := c.result(ctx, s, f)
		if err != nil {
			continue // the message went away since it was indexed
		}
		out.Results = append(out.Results, r)
	}
	return out, searchResult(&b, out), nil
}

func (c *Connector) keywordOnly(ctx context.Context, s *messaging.Store, q messaging.SearchQuery, out SearchOutput, b *strings.Builder) (SearchOutput, string, error) {
	hits, next, err := s.Search(ctx, q)
	if err == nil && len(hits) == 0 && q.Cursor == "" && len(strings.Fields(q.Query)) > 1 {
		// No message has every word: rank messages with any of them.
		q.AnyWord = true
		if hits, next, err = s.Search(ctx, q); err == nil && len(hits) > 0 {
			out.Note = strings.TrimPrefix(out.Note+"; no message has all the words, so these have some of them", "; ")
		}
	}
	if errors.Is(err, messaging.ErrEmptySearch) {
		return SearchOutput{}, "", api.Invalid("give query words that are not all punctuation")
	}
	if err != nil {
		return SearchOutput{}, "", connector.CursorError(err, sqlindex.ErrBadCursor)
	}
	out.Mode, out.NextCursor = ModeKeyword, next
	for i, h := range hits {
		out.Results = append(out.Results, SearchResult{Network: h.Network, ConversationName: h.ConversationName, Snippet: h.Snippet,
			Message: messaging.MessageInfoOf(h.Message), MatchedBy: []string{"keyword"}, Score: 1 / float64(60+i+1)})
	}
	return out, searchResult(b, out), nil
}

// searchResult renders out after whatever b already holds (the contact
// line): a header with count, mode, spaces, cursor and note, then the
// results.
func searchResult(b *strings.Builder, out SearchOutput) string {
	fmt.Fprintf(b, "%d result(s) by %s", len(out.Results), out.Mode)
	if len(out.Spaces) > 0 {
		fmt.Fprintf(b, " (spaces %s)", strings.Join(out.Spaces, ", "))
	}
	if out.NextCursor != "" {
		b.WriteString("; more available, pass cursor " + out.NextCursor)
	}
	b.WriteString(".\n")
	if out.Note != "" {
		b.WriteString("Note: " + out.Note + "\n")
	}
	renderResults(b, out.Results)
	return connector.Text(b.String())
}

func (c *Connector) result(ctx context.Context, s *messaging.Store, f *fused) (SearchResult, error) {
	r := SearchResult{MatchedBy: f.matchedBy, Score: f.score}
	switch {
	case f.keyword != nil:
		r.Network, r.ConversationName, r.Snippet = f.keyword.Network, f.keyword.ConversationName, f.keyword.Snippet
		r.Message = messaging.MessageInfoOf(f.keyword.Message)
	case f.semantic != nil:
		m, err := s.GetMessage(ctx, f.semantic.FirstID)
		if err != nil {
			return r, err
		}
		r.Message = messaging.MessageInfoOf(m)
		r.Network = f.semantic.Network
		if conv, err := s.GetConversation(ctx, f.semantic.ConversationID); err == nil {
			r.ConversationName = conv.Name
		}
	}
	if f.semantic != nil {
		h := f.semantic
		if r.Snippet == "" {
			r.Snippet = excerpt(h.Text, 600)
		}
		r.Window = &Window{FirstMessageID: h.FirstID, LastMessageID: h.LastID, From: connector.RFC3339(h.First), To: connector.RFC3339(h.Last)}
	}
	return r, nil
}

func excerpt(t string, n int) string {
	// Drop the conversation-name header line of window texts.
	if _, rest, ok := strings.Cut(t, "\n"); ok && strings.Contains(rest, ": ") {
		t = rest
	}
	return connector.Clip(t, n)
}

func renderResults(b *strings.Builder, rs []SearchResult) {
	for _, r := range rs {
		snip := strings.ReplaceAll(r.Snippet, "\n", " / ")
		fmt.Fprintf(b, "- [%s] %s / %s / %s (%s): %s (message %s)\n", r.Message.Time, r.Network, r.ConversationName, messaging.SenderLabel(r.Message), strings.Join(r.MatchedBy, "+"), snip, r.Message.ID)
	}
}

func (c *Connector) findSimilar(ctx context.Context, in FindSimilarInput) (FindSimilarOutput, string, error) {
	s, err := c.ready()
	if err != nil {
		return FindSimilarOutput{}, "", err
	}
	sem := c.semantic()
	if sem == nil {
		return FindSimilarOutput{}, "", c.err
	}
	nets, err := messaging.Readable(ctx, in.Networks)
	if err != nil {
		return FindSimilarOutput{}, "", err
	}
	m, err := s.GetMessage(ctx, in.MessageID)
	if err != nil || !slices.Contains(nets, messaging.NetworkOf(m.ConversationID)) {
		return FindSimilarOutput{}, "", api.NotFound("message %q not found", in.MessageID)
	}
	space, err := sem.SpaceOrDefault(in.Space)
	if err != nil {
		return FindSimilarOutput{}, "", err
	}
	vec, self, ok := sem.ItemVector(space, m.ID, m.ConversationID, m.Timestamp.UnixMilli())
	if !ok {
		return FindSimilarOutput{}, "", api.Unavailable("message %q is not embedded in space %s yet (too short, or its chat is still active); try again in a few minutes or use inbox_search", in.MessageID, space)
	}
	k := in.Limit
	if k <= 0 {
		k = 10
	}
	q := messaging.SemanticQuery{MessageFilter: messaging.MessageFilter{Conversations: messaging.ConversationFilter{Networks: nets}}, K: k}
	if in.OtherChatsOnly {
		q.ExceptConversation = m.ConversationID
	}
	hits, err := sem.SearchSimilar(ctx, space, vec, q, self)
	if err != nil {
		return FindSimilarOutput{}, "", err
	}
	out := FindSimilarOutput{Space: space, Results: []SearchResult{}}
	for _, h := range hits {
		hh := h
		r, err := c.result(ctx, s, &fused{semantic: &hh, matchedBy: []string{space}, score: h.Score})
		if err != nil {
			continue
		}
		out.Results = append(out.Results, r)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d similar result(s) in %s.\n", len(out.Results), space)
	renderResults(&b, out.Results)
	return out, connector.Text(b.String()), nil
}
