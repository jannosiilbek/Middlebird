package gtasks

import (
	"context"
	"net/http"

	"google.golang.org/api/option"
	gt "google.golang.org/api/tasks/v1"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/google"
)

// api is the part of the Google Tasks API Middlebird uses. The real
// implementation is rate-limited and retries throttling; tests use a fake.
type api interface {
	Lists(ctx context.Context) ([]*gt.TaskList, error)
	// Tasks returns a list's tasks, completed and hidden ones included;
	// with updatedMin (RFC 3339) only those changed since, deleted ones
	// included.
	Tasks(ctx context.Context, listID, updatedMin string) ([]*gt.Task, error)
	Insert(ctx context.Context, listID, parent string, t *gt.Task) (*gt.Task, error)
	Patch(ctx context.Context, listID string, t *gt.Task) (*gt.Task, error)
	// Move moves a task to another list (destList != "") and/or under a
	// parent ("" for top level).
	Move(ctx context.Context, listID, taskID, destList, parent string) (*gt.Task, error)
	Delete(ctx context.Context, listID, taskID string) error
}

// Google Tasks allows 50,000 requests a day per project and throttles
// bursts; Middlebird stays well below.
const (
	callsPerSecond = 5
	callsBurst     = 10
	pageSize       = 100
)

// pace is how every call of one account is paced (see google.Pace).
var pace = google.Pace(callsPerSecond, callsBurst)

type tasksAPI struct {
	svc  *gt.Service
	pace *connector.Pacer
}

func newTasksAPI(ctx context.Context, _ google.Account, hc *http.Client, p *connector.Pacer) (api, error) {
	svc, err := gt.NewService(ctx, option.WithHTTPClient(hc))
	if err != nil {
		return nil, err
	}
	return &tasksAPI{svc: svc, pace: p}, nil
}

func (a *tasksAPI) Lists(ctx context.Context) ([]*gt.TaskList, error) {
	return google.AllPages(ctx, a.pace, func(token string) (*gt.TaskLists, error) {
		c := a.svc.Tasklists.List().MaxResults(pageSize).Context(ctx)
		if token != "" {
			c = c.PageToken(token)
		}
		return c.Do()
	}, func(r *gt.TaskLists) ([]*gt.TaskList, string) { return r.Items, r.NextPageToken })
}

func (a *tasksAPI) Tasks(ctx context.Context, listID, updatedMin string) ([]*gt.Task, error) {
	return google.AllPages(ctx, a.pace, func(token string) (*gt.Tasks, error) {
		c := a.svc.Tasks.List(listID).MaxResults(pageSize).ShowCompleted(true).ShowHidden(true).Context(ctx)
		if updatedMin != "" {
			c = c.UpdatedMin(updatedMin).ShowDeleted(true)
		}
		if token != "" {
			c = c.PageToken(token)
		}
		return c.Do()
	}, func(r *gt.Tasks) ([]*gt.Task, string) { return r.Items, r.NextPageToken })
}

func (a *tasksAPI) Insert(ctx context.Context, listID, parent string, t *gt.Task) (*gt.Task, error) {
	return google.Call(ctx, a.pace, 1, func() (*gt.Task, error) {
		c := a.svc.Tasks.Insert(listID, t).Context(ctx)
		if parent != "" {
			c = c.Parent(parent)
		}
		return c.Do()
	})
}

func (a *tasksAPI) Patch(ctx context.Context, listID string, t *gt.Task) (*gt.Task, error) {
	return google.Call(ctx, a.pace, 1, func() (*gt.Task, error) { return a.svc.Tasks.Patch(listID, t.Id, t).Context(ctx).Do() })
}

func (a *tasksAPI) Move(ctx context.Context, listID, taskID, destList, parent string) (*gt.Task, error) {
	return google.Call(ctx, a.pace, 1, func() (*gt.Task, error) {
		c := a.svc.Tasks.Move(listID, taskID).Context(ctx)
		if destList != "" {
			c = c.DestinationTasklist(destList)
		}
		if parent != "" {
			c = c.Parent(parent)
		}
		return c.Do()
	})
}

func (a *tasksAPI) Delete(ctx context.Context, listID, taskID string) error {
	_, err := google.Call(ctx, a.pace, 1, func() (struct{}, error) { return struct{}{}, a.svc.Tasks.Delete(listID, taskID).Context(ctx).Do() })
	return err
}
