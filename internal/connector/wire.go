package connector

// Inputs and outputs that tools in every connector share, so paging,
// following changes and time windows read the same everywhere.

// Page is the cursor input of a tool whose results come in pages.
type Page struct {
	Cursor string `json:"cursor,omitempty" jsonschema:"next_cursor from the previous call, for the next page. Keep the other arguments the same."`
}

// NextPage is the cursor output of a tool whose results come in pages.
type NextPage struct {
	NextCursor string `json:"next_cursor,omitempty" jsonschema:"Pass as cursor for the next page. Omitted on the last page."`
}

// FollowHow explains the *_get_updates calling pattern, for their
// descriptions.
const FollowHow = "Call it once without cursor to get a starting cursor (add since to also get recent changes), then pass the returned cursor " +
	"with the same filters each time; when has_more is true, call again right away. "

// Follow is the input of the *_get_updates tools.
type Follow struct {
	Cursor string `json:"cursor,omitempty" jsonschema:"cursor from the previous call. Omit on the first call."`
	Since  string `json:"since,omitempty" jsonschema:"First call only: also return what changed since this time. Without it the first call returns only a starting cursor."`
}

// Followed is the cursor output of the *_get_updates tools.
type Followed struct {
	Cursor  string `json:"cursor" jsonschema:"Pass as cursor on the next call to continue from here. Always present."`
	HasMore bool   `json:"has_more" jsonschema:"True if more changes are already waiting; call again right away."`
}

// FileInput is a file on the Mac running Middlebird that a tool should send.
type FileInput struct {
	Path string `json:"path" jsonschema:"Absolute path of a local file on the Mac running Middlebird."`
}
