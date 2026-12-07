package messaging

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
	"go.yaml.in/yaml/v3"
)

// Embedding spaces. A space is one way of turning messages into vectors: a
// unit (what one vector stands for), how its text is built, a model, and a
// description written for agents, which pick the spaces that fit their
// question. Spaces are defined in <data dir>/index/spaces.yaml; without that
// file the built-in DefaultSpaces apply. Changing a space's definition
// rebuilds that space only.

// Units.
const (
	// UnitWindow is a run of consecutive messages in one conversation.
	UnitWindow = "window"
	// UnitMessage is one message.
	UnitMessage = "message"
)

// SpaceModel is the embedding model of a space.
type SpaceModel struct {
	// Backend is "ollama" (the only one so far).
	Backend string `yaml:"backend" json:"backend"`
	// URL of the backend; default http://127.0.0.1:11434.
	URL  string `yaml:"url,omitempty" json:"url,omitempty"`
	Name string `yaml:"name" json:"name"`
	// QueryPrefix and DocPrefix are prepended to queries and documents, as
	// some models expect (e.g. "query: ").
	QueryPrefix string `yaml:"query_prefix,omitempty" json:"query_prefix,omitempty"`
	DocPrefix   string `yaml:"doc_prefix,omitempty" json:"doc_prefix,omitempty"`
}

// WindowConfig shapes UnitWindow items.
type WindowConfig struct {
	// MaxChars bounds a window's message text (about 4 characters a token).
	MaxChars int `yaml:"max_chars,omitempty" json:"max_chars,omitempty"`
	// MaxGap starts a new window after a pause this long, e.g. "20m".
	MaxGap string `yaml:"max_gap,omitempty" json:"max_gap,omitempty"`
	// Overlap repeats this many messages from the previous window.
	Overlap int `yaml:"overlap,omitempty" json:"overlap,omitempty"`
}

// SpaceConfig defines one embedding space.
type SpaceConfig struct {
	ID          string   `yaml:"id" json:"id"`
	Title       string   `yaml:"title" json:"title"`
	Description string   `yaml:"description" json:"description"`
	Examples    []string `yaml:"examples,omitempty" json:"examples,omitempty"`
	Unit        string   `yaml:"unit" json:"unit"`
	// Networks limits the space to these networks; empty means every chat
	// network (email only when listed, see EmailNetworks).
	Networks []string     `yaml:"networks,omitempty" json:"networks,omitempty"`
	Window   WindowConfig `yaml:"window,omitempty" json:"window,omitempty"`
	// MinChars skips shorter messages (UnitMessage).
	MinChars int        `yaml:"min_chars,omitempty" json:"min_chars,omitempty"`
	Model    SpaceModel `yaml:"model" json:"model"`
	// Default spaces are searched when an agent names none.
	Default bool `yaml:"default,omitempty" json:"default,omitempty"`
}

// DefaultSpaces are used when spaces.yaml does not exist. The models were
// chosen by testing on the user's own chats (Estonian, English, Russian).
func DefaultSpaces() []SpaceConfig {
	return []SpaceConfig{
		{
			ID:    "chat-meaning",
			Title: "What chats are about",
			Description: "Windows of consecutive chat messages (a pause of 20 minutes starts a new one, up to about 350 tokens), as \"Name: text\" lines " +
				"under the chat's name. Captures topics, plans, recommendations and decisions in a conversation, across Estonian, English and Russian, " +
				"also when the question uses different words than the chat. Weak for exact names, numbers and codes: use keyword search for those.",
			Examples: []string{"who recommended a dentist", "the trip plans with Kristo", "kus me airsofti mängisime"},
			Unit:     UnitWindow,
			Window:   WindowConfig{MaxChars: 1200, MaxGap: "20m", Overlap: 1},
			Model:    SpaceModel{Backend: "ollama", Name: "snowflake-arctic-embed2", QueryPrefix: "query: "},
			Default:  true,
		},
		{
			ID:    "message-meaning",
			Title: "Single messages by meaning",
			Description: "Each message of 40 characters or more on its own, without its context. Finds individual requests, questions, promises " +
				"and statements (\"can you send me the invoice\") by meaning. Weaker than chat-meaning for topics spread over several messages.",
			Examples: []string{"someone asking me for money", "a promise to call back"},
			Unit:     UnitMessage,
			MinChars: 40,
			Model:    SpaceModel{Backend: "ollama", Name: "bge-m3"},
		},
		{
			ID:    "email-meaning",
			Title: "What emails are about",
			Description: "Each email on its own: subject, sender and the plain-text body (the first few thousand words). Finds mail by topic or intent " +
				"(\"the invoice from the accountant\", \"flight booking confirmation\") across Estonian and English, also when the words differ. " +
				"Use keyword search for exact order numbers or addresses.",
			Examples: []string{"the contract draft from the lawyer", "which flights did I book for November"},
			Unit:     UnitMessage,
			Networks: slices.Clone(EmailNetworks),
			MinChars: 1,
			Model:    SpaceModel{Backend: "ollama", Name: "bge-m3"},
			Default:  true,
		},
	}
}

// SpacesFile is where spaces are configured, next to the shared index.
func SpacesFile(dataDir string) string {
	return filepath.Join(dataDir, sqlindex.IndexDir, "spaces.yaml")
}

// LoadSpaces reads spaces.yaml under dataDir, or returns DefaultSpaces when
// it does not exist.
func LoadSpaces(dataDir string) ([]SpaceConfig, error) {
	b, err := os.ReadFile(SpacesFile(dataDir)) // #nosec G304 -- under the data dir
	if errors.Is(err, os.ErrNotExist) {
		sp := DefaultSpaces()
		for i := range sp {
			if err := sp[i].normalize(); err != nil {
				return nil, err
			}
		}
		return sp, nil
	}
	if err != nil {
		return nil, err
	}
	var f struct {
		Spaces []SpaceConfig `yaml:"embedding_spaces"`
	}
	if err := yaml.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("parse %s: %w", SpacesFile(dataDir), err)
	}
	for i := range f.Spaces {
		if err := f.Spaces[i].normalize(); err != nil {
			return nil, fmt.Errorf("%s: %w", SpacesFile(dataDir), err)
		}
	}
	return f.Spaces, nil
}

func (c *SpaceConfig) normalize() error {
	if c.ID == "" || c.Model.Name == "" {
		return errors.New("every embedding space needs an id and a model name")
	}
	if c.Unit != UnitWindow && c.Unit != UnitMessage {
		return fmt.Errorf("space %s: unit must be %s or %s", c.ID, UnitWindow, UnitMessage)
	}
	if c.Model.Backend == "" {
		c.Model.Backend = "ollama"
	}
	if c.Model.Backend != "ollama" {
		return fmt.Errorf("space %s: unknown backend %q (supported: ollama)", c.ID, c.Model.Backend)
	}
	if c.Unit == UnitWindow {
		if c.Window.MaxChars <= 0 {
			c.Window.MaxChars = 1200
		}
		if c.Window.MaxGap == "" {
			c.Window.MaxGap = "20m"
		}
		if _, err := time.ParseDuration(c.Window.MaxGap); err != nil {
			return fmt.Errorf("space %s: window.max_gap: %w", c.ID, err)
		}
	}
	slices.Sort(c.Networks)
	return nil
}

// hash identifies everything that changes a space's vectors (not its
// description or examples).
func (c SpaceConfig) hash() string {
	b, _ := json.Marshal(struct {
		Unit     string
		Networks []string
		Window   WindowConfig
		MinChars int
		Model    SpaceModel
	}{c.Unit, c.Networks, c.Window, c.MinChars, SpaceModel{Backend: c.Model.Backend, Name: c.Model.Name, DocPrefix: c.Model.DocPrefix}})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

func (c SpaceConfig) maxGap() time.Duration {
	d, _ := time.ParseDuration(c.Window.MaxGap)
	return d
}

// EmailNetworks hold email, which a space only covers when it lists the
// network: chat windows and email are embedded differently.
var EmailNetworks = []string{"gmail", "outlook"}

// Covers reports whether the space embeds messages of network.
func (c SpaceConfig) Covers(network string) bool {
	if len(c.Networks) == 0 {
		return !slices.Contains(EmailNetworks, network)
	}
	return slices.Contains(c.Networks, network)
}

const spacesSchema = `
CREATE TABLE IF NOT EXISTS embedding_spaces (
	id          TEXT PRIMARY KEY,
	config_hash TEXT NOT NULL,
	dims        INTEGER NOT NULL DEFAULT 0,
	updated_at  INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS space_items (
	space_id        TEXT NOT NULL,
	item_id         TEXT NOT NULL,
	conversation_id TEXT NOT NULL,
	first_ts        INTEGER NOT NULL,
	last_ts         INTEGER NOT NULL,
	first_id        TEXT NOT NULL,
	last_id         TEXT NOT NULL,
	senders         TEXT NOT NULL DEFAULT '',
	from_me         INTEGER NOT NULL DEFAULT 0,
	text            TEXT NOT NULL,
	text_hash       TEXT NOT NULL,
	vec             BLOB,
	scale           REAL NOT NULL DEFAULT 0,
	PRIMARY KEY (space_id, item_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS space_items_by_conversation ON space_items (space_id, conversation_id);
`
