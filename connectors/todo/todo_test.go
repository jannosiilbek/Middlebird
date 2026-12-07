package todo

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/todo"
)

// fakeSource is an in-memory task app.
type fakeSource struct {
	name  string
	caps  todo.Capabilities
	acct  todo.Account
	tasks map[string]todo.Task
	n     int
}

func (f *fakeSource) Name() string                    { return f.name }
func (f *fakeSource) Title() string                   { return "Fake " + f.name }
func (f *fakeSource) Capabilities() todo.Capabilities { return f.caps }
func (f *fakeSource) Delete(_ context.Context, t todo.Task) error {
	delete(f.tasks, t.ID)
	return nil
}

func (f *fakeSource) Status(context.Context) []todo.AccountStatus {
	return []todo.AccountStatus{{Account: f.acct, State: todo.AccountOK}}
}

func (f *fakeSource) Create(_ context.Context, l todo.List, in todo.Fields) (todo.Task, error) {
	f.n++
	native := fmt.Sprintf("t%d", f.n)
	t := todo.Task{ID: todo.TaskID(f.acct.ID, native), AccountID: f.acct.ID, ListID: l.ID, NativeID: native,
		Title: in.Title, Notes: in.Notes, Due: in.Due, Priority: in.Priority, ParentID: in.ParentID}
	f.tasks[t.ID] = t
	return t, nil
}

func (f *fakeSource) Update(_ context.Context, t todo.Task, c todo.Changes) (todo.Task, error) {
	if c.Title != nil {
		t.Title = *c.Title
	}
	if c.Due != nil {
		t.Due = *c.Due
	}
	if c.Completed != nil {
		t.Completed = *c.Completed
	}
	if c.ListID != nil {
		t.ListID = *c.ListID
	}
	f.tasks[t.ID] = t
	return t, nil
}

func setup(t *testing.T) (*Connector, *fakeSource, *fakeSource) {
	t.Helper()
	ctx := context.Background()
	s, err := todo.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c := New()
	c.store.Set(s)
	t.Cleanup(func() { _ = c.Stop(ctx) })
	rem := &fakeSource{name: "reminders", caps: todo.Capabilities{DueTime: true, Priority: true, URL: true}, tasks: map[string]todo.Task{},
		acct: todo.Account{ID: "reminders:icloud", Source: "reminders", Alias: "icloud", Name: "iCloud"}}
	gt := &fakeSource{name: "gtasks", caps: todo.Capabilities{Subtasks: true}, tasks: map[string]todo.Task{},
		acct: todo.Account{ID: "gtasks:work", Source: "gtasks", Alias: "work", Name: "me@work.example"}}
	for _, f := range []*fakeSource{rem, gt} {
		todo.Registry.Register(f)
		t.Cleanup(func() { todo.Registry.Unregister(f) })
		_ = s.PutAccount(ctx, f.acct)
		_ = s.ReplaceLists(ctx, f.acct.ID, []todo.List{
			{ID: todo.ListID(f.acct.ID, "inbox"), NativeID: "inbox", Title: "Inbox", Default: true},
			{ID: todo.ListID(f.acct.ID, "shop"), NativeID: "shop", Title: "Shopping"},
		})
	}
	return c, rem, gt
}

func as(scopes ...string) context.Context {
	return api.WithCaller(context.Background(), api.Caller{Scopes: scopes})
}

func TestCreateCompleteDelete(t *testing.T) {
	c, rem, _ := setup(t)
	ctx := as("todo:read", "todo:write")

	// Without a list, tasks go to Reminders' default list.
	out, _, err := c.createTask(ctx, CreateTaskInput{Title: "Buy milk", Due: "2026-10-31T09:00", Priority: "high"})
	if err != nil || out.Task.Source != "reminders" || out.Task.List != "Inbox" || out.Task.Priority != "high" || !strings.HasPrefix(out.Task.Due, "2026-10-31T") {
		t.Fatalf("create = %+v %v", out.Task, err)
	}
	if len(rem.tasks) != 1 {
		t.Errorf("reminders has %d tasks", len(rem.tasks))
	}

	// Lists by title repeat across accounts, so account narrows them.
	if _, _, err := c.createTask(ctx, CreateTaskInput{Title: "x", List: "Shopping"}); err == nil || !strings.Contains(err.Error(), "several lists") {
		t.Errorf("ambiguous list err = %v", err)
	}
	out2, _, err := c.createTask(ctx, CreateTaskInput{Title: "Eggs", List: "Shopping", Account: "work"})
	if err != nil || out2.Task.Account != "gtasks:work" {
		t.Fatalf("create in gtasks = %+v %v", out2.Task, err)
	}

	// Google Tasks has no due times: refused before anything changes.
	if _, _, err := c.createTask(ctx, CreateTaskInput{Title: "x", List: "Shopping", Account: "work", Due: "2026-10-31T09:00"}); err == nil || !strings.Contains(err.Error(), "only a due date") {
		t.Errorf("due time err = %v", err)
	}

	done, _, err := c.completeTasks(ctx, CompleteTasksInput{TaskIDs: []string{out.Task.ID, out2.Task.ID, "gtasks:work/nope"}})
	if err != nil || len(done.Tasks) != 2 || !done.Tasks[0].Completed || len(done.Failed) != 1 {
		t.Errorf("complete = %+v %v", done, err)
	}
	list, _, _ := c.listTasks(ctx, ListTasksInput{})
	if len(list.Tasks) != 0 {
		t.Errorf("open after complete = %+v", list.Tasks)
	}
	list, _, _ = c.listTasks(ctx, ListTasksInput{Status: "completed", Filters: Filters{Sources: []string{"gtasks"}}})
	if len(list.Tasks) != 1 || list.Tasks[0].Title != "Eggs" {
		t.Errorf("completed gtasks = %+v", list.Tasks)
	}

	if _, _, err := c.deleteTask(ctx, DeleteTaskInput{TaskID: out.Task.ID}); err != nil || len(rem.tasks) != 0 {
		t.Errorf("delete = %v, %d left", err, len(rem.tasks))
	}
	ups, _, _ := c.getUpdates(ctx, GetUpdatesInput{Since: "2000-01-01T00:00:00Z"})
	if n := len(ups.Updates); n != 2 || ups.Updates[1].Change != todo.ChangeDeleted {
		t.Errorf("updates = %+v", ups.Updates)
	}
}

func TestScopes(t *testing.T) {
	c, rem, gt := setup(t)
	// A token for Google Tasks only creates there, even without a list.
	out, _, err := c.createTask(as("gtasks:write"), CreateTaskInput{Title: "Report"})
	if err != nil || out.Task.Source != "gtasks" || len(gt.tasks) != 1 || len(rem.tasks) != 0 {
		t.Fatalf("create = %+v %v", out.Task, err)
	}
	if _, _, err := c.listTasks(as("gtasks:write"), ListTasksInput{}); err == nil {
		t.Error("write scope listed tasks")
	}
	if _, _, err := c.listTasks(as("reminders:read"), ListTasksInput{Filters: Filters{Sources: []string{"gtasks"}}}); err == nil {
		t.Error("reminders:read listed gtasks")
	}
	list, _, err := c.listTasks(as("reminders:read"), ListTasksInput{})
	if err != nil || len(list.Tasks) != 0 {
		t.Errorf("reminders:read sees %+v %v", list.Tasks, err)
	}
	if _, _, err := c.updateTask(as("reminders:write"), UpdateTaskInput{TaskID: out.Task.ID, Title: ptr("x")}); err == nil {
		t.Error("reminders:write changed a gtasks task")
	}
	acc, _, err := c.listAccounts(as("todo:read"), ListAccountsInput{})
	if err != nil || len(acc.Accounts) != 2 || acc.Accounts[0].Source != "reminders" || len(acc.Accounts[0].Lists) != 2 {
		t.Errorf("accounts = %+v %v", acc, err)
	}
}

func TestCollectionScope(t *testing.T) {
	c, rem, gt := setup(t)
	work := as("gtasks:read", "gtasks:write")
	task, _, err := c.createTask(work, CreateTaskInput{Title: "Scoped task", List: "Shopping"})
	if err != nil || task.Task.Account != gt.acct.ID {
		t.Fatalf("scoped create by shared title: %+v, %v", task, err)
	}
	list, _, err := c.listTasks(work, ListTasksInput{Lists: []string{"Shopping"}})
	if err != nil || len(list.Tasks) != 1 || list.Tasks[0].ID != task.Task.ID {
		t.Fatalf("scoped read by shared title: %+v, %v", list, err)
	}
	if _, _, err := c.listTasks(work, ListTasksInput{Lists: []string{todo.ListID(rem.acct.ID, "shop")}}); api.KindOf(err) != api.KindNotFound {
		t.Errorf("hidden list by ID: %v", err)
	}

	s, err := c.open()
	if err != nil {
		t.Fatal(err)
	}
	other := todo.Account{ID: "gtasks:other", Source: "gtasks", Alias: "other"}
	if err := s.PutAccount(work, other); err != nil {
		t.Fatal(err)
	}
	otherList := todo.ListID(other.ID, "shop")
	if err := s.ReplaceLists(work, other.ID, []todo.List{{ID: otherList, NativeID: "shop", Title: "Shopping"}}); err != nil {
		t.Fatal(err)
	}
	_, _, err = c.listTasks(work, ListTasksInput{Lists: []string{"Shopping"}})
	if api.KindOf(err) != api.KindInvalid || !strings.Contains(err.Error(), otherList) || strings.Contains(err.Error(), rem.acct.ID) {
		t.Errorf("ambiguity must list only visible candidates: %v", err)
	}
	if _, _, err := c.createTask(work, CreateTaskInput{Title: "Invalid destination", Account: gt.acct.ID, List: otherList}); api.KindOf(err) != api.KindNotFound {
		t.Errorf("account conflicts with list ID: %v", err)
	}
	if _, _, err := c.updateTask(work, UpdateTaskInput{TaskID: task.Task.ID, List: &otherList}); api.KindOf(err) != api.KindNotFound {
		t.Errorf("move to another account: %v", err)
	}
	if _, _, err := c.createTask(work, CreateTaskInput{Title: "Invalid parent", Account: other.ID, ParentID: task.Task.ID}); api.KindOf(err) != api.KindNotFound {
		t.Errorf("account conflicts with parent: %v", err)
	}
	if len(gt.tasks) != 1 || gt.tasks[task.Task.ID].ListID != task.Task.ListID || len(rem.tasks) != 0 {
		t.Fatal("out-of-selection requests changed a fake source")
	}
	child, _, err := c.createTask(work, CreateTaskInput{Title: "Child", Account: gt.acct.ID, ParentID: task.Task.ID})
	if err != nil || child.Task.ParentID != task.Task.ID || child.Task.ListID != task.Task.ListID {
		t.Fatalf("valid parent selection: %+v, %v", child, err)
	}
}

func ptr[T any](v T) *T { return &v }

func TestFrom(t *testing.T) {
	c, _, _ := setup(t)
	ctx := as("todo:read", "todo:write")
	// A task made from a message keeps it: shown as from, listed by its
	// conversation, changed or forgotten with an update.
	from := &todo.From{ConversationID: "whatsapp:avery", MessageID: "m2"}
	if _, _, err := c.createTask(ctx, CreateTaskInput{Title: "x", From: &todo.From{}}); err == nil {
		t.Error("from without a conversation")
	}
	out3, _, err := c.createTask(ctx, CreateTaskInput{Title: "Send Avery the slides", From: from})
	if err != nil || out3.Task.From == nil || *out3.Task.From != *from {
		t.Fatalf("create from = %+v %v", out3.Task, err)
	}
	byConv, _, _ := c.listTasks(ctx, ListTasksInput{ConversationID: "whatsapp:avery"})
	if len(byConv.Tasks) != 1 || byConv.Tasks[0].ID != out3.Task.ID {
		t.Fatalf("by conversation = %+v", byConv.Tasks)
	}
	upd, _, err := c.updateTask(ctx, UpdateTaskInput{TaskID: out3.Task.ID, From: &todo.From{}})
	if err != nil || upd.Task.From != nil {
		t.Fatalf("forget from = %+v %v", upd.Task, err)
	}
	if _, _, err := c.deleteTask(ctx, DeleteTaskInput{TaskID: out3.Task.ID}); err != nil {
		t.Fatal(err)
	}
}
