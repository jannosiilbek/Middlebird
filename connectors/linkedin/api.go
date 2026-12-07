package linkedin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

// api is the part of linkedingo.Client the connector uses. Tests replace it
// with a fake, since the library talks to fixed linkedin.com URLs.
type api interface {
	GetCurrentUserProfile(ctx context.Context) (*linkedingo.UserProfile, error)
	GetConversationsUpdatedBefore(ctx context.Context, before time.Time) (*linkedingo.CollectionResponse[linkedingo.ConversationCursorMetadata, linkedingo.Conversation], error)
	GetConversationsBySyncToken(ctx context.Context) (*linkedingo.CollectionResponse[linkedingo.ConversationSyncMetadata, linkedingo.Conversation], error)
	GetMessagesBefore(ctx context.Context, conv linkedingo.URN, before time.Time, count int) (*linkedingo.CollectionResponse[linkedingo.MessageMetadata, linkedingo.Message], error)
	GetMessagesWithPrevCursor(ctx context.Context, conv linkedingo.URN, prevCursor string, count int) (*linkedingo.CollectionResponse[linkedingo.MessageMetadata, linkedingo.Message], error)
	UploadMedia(ctx context.Context, typ linkedingo.MediaUploadType, filename, contentType string, size int, r io.Reader) (linkedingo.URN, error)
	SendMessage(ctx context.Context, conv linkedingo.URN, body linkedingo.SendMessageBody, rc []linkedingo.SendRenderContent, transactionID string) (*linkedingo.MessageSentResponse, error)
	GetFeedDashUpdates(ctx context.Context, update linkedingo.URN) (*linkedingo.IncludedData, error)
	MarkConversationRead(ctx context.Context, conv ...linkedingo.URN) (*linkedingo.MarkThreadReadResponse, error)
	MarkConversationUnread(ctx context.Context, conv ...linkedingo.URN) (*linkedingo.MarkThreadReadResponse, error)
}

// safeAPI turns panics inside linkedingo (it dereferences optional parts of
// LinkedIn's responses) and empty responses into errors, so a changed
// LinkedIn response cannot take down `middlebird serve`. It is also where every
// request meets the Pacer (see pace): reads wait for their turn, and the
// errors of what the user asked for (sends, uploads, read marks) are
// observed, so a rate limit there pauses the background reads too.
type safeAPI struct {
	c    *linkedingo.Client
	pace *connector.Pacer
}

var errEmpty = errors.New("LinkedIn returned an empty response")

// read paces a background read and guards it.
func read[T any](ctx context.Context, p *connector.Pacer, f func() (*T, error)) (*T, error) {
	return connector.Paced(ctx, p, 1, func() (*T, error) { return guard(f) })
}

func guard[T any](f func() (*T, error)) (out *T, err error) {
	defer func() {
		if r := recover(); r != nil {
			out, err = nil, fmt.Errorf("unexpected LinkedIn response: %v", r)
		}
	}()
	out, err = f()
	if err == nil && out == nil {
		err = errEmpty
	}
	return out, err
}

func (s safeAPI) GetCurrentUserProfile(ctx context.Context) (*linkedingo.UserProfile, error) {
	return read(ctx, s.pace, func() (*linkedingo.UserProfile, error) { return s.c.GetCurrentUserProfile(ctx) })
}

func (s safeAPI) GetConversationsUpdatedBefore(ctx context.Context, before time.Time) (*linkedingo.CollectionResponse[linkedingo.ConversationCursorMetadata, linkedingo.Conversation], error) {
	return read(ctx, s.pace, func() (*linkedingo.CollectionResponse[linkedingo.ConversationCursorMetadata, linkedingo.Conversation], error) {
		return s.c.GetConversationsUpdatedBefore(ctx, before)
	})
}

func (s safeAPI) GetConversationsBySyncToken(ctx context.Context) (*linkedingo.CollectionResponse[linkedingo.ConversationSyncMetadata, linkedingo.Conversation], error) {
	return read(ctx, s.pace, func() (*linkedingo.CollectionResponse[linkedingo.ConversationSyncMetadata, linkedingo.Conversation], error) {
		return s.c.GetConversationsBySyncToken(ctx)
	})
}

func (s safeAPI) GetMessagesBefore(ctx context.Context, conv linkedingo.URN, before time.Time, count int) (*linkedingo.CollectionResponse[linkedingo.MessageMetadata, linkedingo.Message], error) {
	return read(ctx, s.pace, func() (*linkedingo.CollectionResponse[linkedingo.MessageMetadata, linkedingo.Message], error) {
		return s.c.GetMessagesBefore(ctx, conv, before, count)
	})
}

func (s safeAPI) GetMessagesWithPrevCursor(ctx context.Context, conv linkedingo.URN, prevCursor string, count int) (*linkedingo.CollectionResponse[linkedingo.MessageMetadata, linkedingo.Message], error) {
	return read(ctx, s.pace, func() (*linkedingo.CollectionResponse[linkedingo.MessageMetadata, linkedingo.Message], error) {
		return s.c.GetMessagesWithPrevCursor(ctx, conv, prevCursor, count)
	})
}

func (s safeAPI) UploadMedia(ctx context.Context, typ linkedingo.MediaUploadType, filename, contentType string, size int, r io.Reader) (u linkedingo.URN, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("unexpected LinkedIn response: %v", r)
		}
		err = s.pace.Observe(err)
	}()
	return s.c.UploadMedia(ctx, typ, filename, contentType, size, r)
}

func (s safeAPI) MarkConversationRead(ctx context.Context, conv ...linkedingo.URN) (*linkedingo.MarkThreadReadResponse, error) {
	out, err := guard(func() (*linkedingo.MarkThreadReadResponse, error) { return s.c.MarkConversationRead(ctx, conv...) })
	return out, s.pace.Observe(err)
}

func (s safeAPI) MarkConversationUnread(ctx context.Context, conv ...linkedingo.URN) (*linkedingo.MarkThreadReadResponse, error) {
	out, err := guard(func() (*linkedingo.MarkThreadReadResponse, error) { return s.c.MarkConversationUnread(ctx, conv...) })
	return out, s.pace.Observe(err)
}

func (s safeAPI) SendMessage(ctx context.Context, conv linkedingo.URN, body linkedingo.SendMessageBody, rc []linkedingo.SendRenderContent, transactionID string) (*linkedingo.MessageSentResponse, error) {
	out, err := guard(func() (*linkedingo.MessageSentResponse, error) {
		return s.c.SendMessage(ctx, conv, body, rc, transactionID)
	})
	return out, s.pace.Observe(err)
}

func (s safeAPI) GetFeedDashUpdates(ctx context.Context, update linkedingo.URN) (*linkedingo.IncludedData, error) {
	return read(ctx, s.pace, func() (*linkedingo.IncludedData, error) { return s.c.GetFeedDashUpdates(ctx, update) })
}

// isAuthError reports whether LinkedIn rejected the session: the li_at
// cookie was deleted, or a request was answered with 401 or a redirect to
// the login page.
func isAuthError(err error) bool {
	if errors.Is(err, linkedingo.ErrTokenInvalidated) {
		return true
	}
	switch statusCode(err) {
	case http.StatusUnauthorized, http.StatusFound, http.StatusSeeOther:
		return true
	}
	return false
}

func statusCode(err error) int {
	var re *linkedingo.ResponseError
	if errors.As(err, &re) {
		return re.StatusCode
	}
	return 0
}
