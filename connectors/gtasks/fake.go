package gtasks

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	gt "google.golang.org/api/tasks/v1"

	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/google/googlefake"
)

// NewFake returns the account of address with the default list, My Tasks.
func NewFake(address string) *Fake {
	return &Fake{address: address, now: clock.Now, lists: []*gt.TaskList{{Id: "default", Title: "My Tasks"}}, tasks: map[string][]*gt.Task{}}
}

// stamp is a time as Google Tasks writes it.
func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// addList adds a list and returns its ID.
func (f *Fake) addList(title string) string {
	f.n++
	id := fmt.Sprintf("list%d", f.n)
	f.lists = append(f.lists, &gt.TaskList{Id: id, Title: title})
	return id
}

// Task is a task to put in a fake account (see Fake.AddTask).
type Task struct {
	// List is the list's title, added if new; empty is the first list.
	List  string
	Title string
	Notes string
	// Due is a date (YYYY-MM-DD) or empty.
	Due  string
	Done bool
}

// AddTask adds t and returns its ID.
func (f *Fake) AddTask(t Task) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	list := f.lists[0].Id
	if t.List != "" {
		list = ""
		for _, l := range f.lists {
			if l.Title == t.List {
				list = l.Id
			}
		}
		if list == "" {
			list = f.addList(t.List)
		}
	}
	f.n++
	gtk := &gt.Task{Id: fmt.Sprintf("task%d", f.n), Title: t.Title, Notes: t.Notes, Status: "needsAction", Updated: stamp(f.now())}
	if t.Due != "" {
		gtk.Due = t.Due + "T00:00:00.000Z"
	}
	if t.Done {
		c := gtk.Updated
		gtk.Status, gtk.Completed = "completed", &c
	}
	f.tasks[list] = append(f.tasks[list], gtk)
	return gtk.Id
}

// wrote is the write of task t (kind create, update, complete or delete)
// for the hooks, which are told once the account is unlocked.
func wrote(kind string, t *gt.Task) googlefake.Write {
	return googlefake.Write{Kind: kind, ID: t.Id, Title: t.Title}
}

// Fake is an in-memory Google Tasks account, the Tasks API of Middlebird's
// tests and simulator (see Connector.UseFakes). Its Hooks are told every
// task Middlebird writes.
type Fake struct {
	googlefake.Hooks
	address string
	now     func() time.Time

	mu    sync.Mutex
	lists []*gt.TaskList
	tasks map[string][]*gt.Task // by list
	n     int
}

// Lists implements the Google Tasks API (api).
func (f *Fake) Lists(context.Context) ([]*gt.TaskList, error) {
	if err := f.Check("Lists"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lists, nil
}

// Tasks implements the Google Tasks API (api).
func (f *Fake) Tasks(_ context.Context, list, updatedMin string) ([]*gt.Task, error) {
	if err := f.Check("Tasks"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*gt.Task
	for _, t := range f.tasks[list] {
		if updatedMin == "" && t.Deleted {
			continue
		}
		if updatedMin == "" || t.Updated >= updatedMin {
			out = append(out, t)
		}
	}
	return out, nil
}

func (f *Fake) find(list, id string) (*gt.Task, int) {
	for i, t := range f.tasks[list] {
		if t.Id == id {
			return t, i
		}
	}
	return nil, -1
}

// Insert implements the Google Tasks API (api).
func (f *Fake) Insert(_ context.Context, list, parent string, t *gt.Task) (*gt.Task, error) {
	if err := f.Check("Insert"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.n++
	c := *t
	c.Id, c.Parent, c.Status, c.Updated = fmt.Sprintf("n%d", f.n), parent, "needsAction", stamp(f.now())
	f.tasks[list] = append(f.tasks[list], &c)
	f.mu.Unlock()
	f.Wrote(wrote(googlefake.WriteCreate, &c))
	return &c, nil
}

// Patch implements the Google Tasks API (api).
func (f *Fake) Patch(_ context.Context, list string, p *gt.Task) (*gt.Task, error) {
	if err := f.Check("Patch"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	t, _ := f.find(list, p.Id)
	if t == nil || t.Deleted {
		f.mu.Unlock()
		return nil, googlefake.ErrNotFound
	}
	b, _ := json.Marshal(p)
	_ = json.Unmarshal(b, t)
	for _, f := range p.NullFields {
		switch f {
		case "Due":
			t.Due = ""
		case "Notes":
			t.Notes = ""
		}
	}
	kind := googlefake.WriteUpdate
	switch p.Status {
	case "completed":
		c := stamp(f.now())
		t.Completed, kind = &c, googlefake.WriteComplete
	case "needsAction":
		t.Completed = nil
	}
	t.Updated = stamp(f.now())
	w := wrote(kind, t)
	f.mu.Unlock()
	f.Wrote(w)
	return t, nil
}

// Move implements the Google Tasks API (api).
func (f *Fake) Move(_ context.Context, list, id, dest, parent string) (*gt.Task, error) {
	if err := f.Check("Move"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	t, i := f.find(list, id)
	if t == nil || t.Deleted {
		f.mu.Unlock()
		return nil, googlefake.ErrNotFound
	}
	if dest != "" {
		f.tasks[list] = append(f.tasks[list][:i], f.tasks[list][i+1:]...)
		f.tasks[dest] = append(f.tasks[dest], t)
	}
	t.Parent, t.Updated = parent, stamp(f.now())
	w := wrote(googlefake.WriteUpdate, t)
	f.mu.Unlock()
	f.Wrote(w)
	return t, nil
}

// Delete implements the Google Tasks API (api).
func (f *Fake) Delete(_ context.Context, list, id string) error {
	if err := f.Check("Delete"); err != nil {
		return err
	}
	f.mu.Lock()
	t, _ := f.find(list, id)
	if t == nil || t.Deleted {
		f.mu.Unlock()
		return googlefake.ErrNotFound
	}
	// The tombstone stays for syncs that ask for changes since a time.
	t.Deleted, t.Updated = true, stamp(f.now())
	w := wrote(googlefake.WriteDelete, t)
	f.mu.Unlock()
	f.Wrote(w)
	return nil
}
