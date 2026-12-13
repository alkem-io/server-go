package kind

import (
	"bytes"
	"cmp"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"html/template"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	text "text/template"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

type noticeFact struct {
	Attribution struct {
		Effective uuid.UUID `json:"effective"`
	} `json:"attribution"`
	OccurredAt      time.Time `json:"occurred_at"`
	CapturePosition time.Time `json:"capture_position"`
	BecameVerified  bool      `json:"became_verified"`
	Direction       string    `json:"direction"`
}

type noticeCopy struct {
	Subject     NotificationFace
	Author      NotificationFace
	FirstName   string
	SubjectURL  string
	AuthorURL   string
	Preferences string
	Date        string
	Message     string
	Roles       string
	Action      string
	ReplyTo     string
	UnreadRooms []NotificationUnreadRoom
	ActorID     uuid.UUID
}

type notice struct {
	template string
	title    string
	body     string
	space    bool
}

func init() {
	registerNotice("platform_admin_user_profile_created", platformNoticeRecipients("users-admin"),
		notice{template: "registration", title: "New user registered",
			body: "A new user profile has been created on the platform"})
	registerNotice("signup_welcome", verifiedUserRecipients,
		notice{template: "welcome", title: "Welcome to Alkemio",
			body: "Your account has been created successfully"})
	registerNotice("password_changed", noticeSubjectRecipients,
		notice{template: "password"})
	registerNotice("second_factor_changed", noticeSubjectRecipients,
		notice{template: "second_factor"})
	registerNotice("platform_admin_space_created", platformNoticeRecipients("support", "license-manager"),
		notice{template: "space", title: "New space: ", space: true})
}

func noticeSubjectRecipients(event OutboxEvent, _ noticeFact) NotificationAudience {
	return recipientsNamed(event.AggregateID)
}

func verifiedUserRecipients(event OutboxEvent, fact noticeFact) NotificationAudience {
	return noticeSubjectRecipients(event, fact).when(fact.BecameVerified)
}

func platformNoticeRecipients(roles ...credential.Role) func(OutboxEvent, noticeFact) NotificationAudience {
	return func(event OutboxEvent, fact noticeFact) NotificationAudience {
		return recipientsAt(entity.PlatformID, roles...).exceptPush(cmp.Or(fact.Attribution.Effective, event.AggregateID))
	}
}

func registerNotice(purpose string, recipients func(OutboxEvent, noticeFact) NotificationAudience, spec notice) {
	RegisterNotification(purpose, NotificationHandler{Resolve: resolveNotificationFact(func(_ context.Context, event OutboxEvent, origin string, reads NotificationReads, fact noticeFact) (NotificationAudience, NotificationRenderer, error) {
		var render NotificationRenderer
		return recipients(event, fact), func(ctx context.Context, input NotificationRenderInput) (json.RawMessage, error) {
			if render == nil {
				details, err := reads.Faces(ctx, event.AggregateID, fact.Attribution.Effective)
				if err != nil {
					return nil, err
				}
				subject, found := details[event.AggregateID]
				author := details[fact.Attribution.Effective]
				if !found || spec.space && author.DisplayName == "" {
					return nil, domain.ErrNotFound
				}
				content := noticeCopy{Subject: subject, Author: author, SubjectURL: origin + subject.Path, ActorID: fact.Attribution.Effective}
				timestamp := fact.CapturePosition
				dateLayout := "02/01/2006, 15:04:05 UTC"
				if spec.space {
					timestamp = fact.OccurredAt
					dateLayout = "02/01/2006, 15:04:05" // The legacy space template appends UTC.
				}
				content.Date = timestamp.UTC().Format(dateLayout)
				render = renderNotice(event, spec, content, origin)
			}
			return render(ctx, input)
		}, nil
	})})
}

func renderNotice(event OutboxEvent, spec notice, common noticeCopy, origin string) NotificationRenderer {
	refs := map[string][]uuid.UUID{"actors": {event.AggregateID}}
	title, body, path := spec.title, spec.body, "/"
	if spec.space {
		title, body, path = title+common.Subject.DisplayName, common.Author.DisplayName+" created a new space", common.Subject.Path
		refs["actors"], refs["spaces"] = []uuid.UUID{common.ActorID}, []uuid.UUID{event.AggregateID}
	}
	return renderLiveNotice(origin, liveNotice{title, body, path, spec.template}, liveNoticeMail{noticeCopy: common}, refs)
}

func renderNotificationEmail(name, replyTo string, data any) (json.RawMessage, error) {
	var renderedSubject, message bytes.Buffer
	if err := notificationSubjects.ExecuteTemplate(&renderedSubject, name, data); err != nil {
		return nil, err
	}
	subject := strings.NewReplacer("\r", " ", "\n", " ").Replace(renderedSubject.String())
	message.WriteString("Subject: " + mime.QEncoding.Encode("UTF-8", subject) + "\r\n")
	if replyTo != "" {
		message.WriteString("Reply-To: " + (&mail.Address{Address: replyTo}).String() + "\r\n")
	}
	message.WriteString("MIME-Version: 1.0\r\nContent-Type: text/html; charset=UTF-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
	body := quotedprintable.NewWriter(&message)
	if err := errors.Join(emailTemplates.ExecuteTemplate(body, name, data), body.Close()); err != nil {
		return nil, err
	}
	return json.Marshal(message.Bytes())
}

//go:embed notification_mail/*.html notification_mail/*.txt
var notificationMailFiles embed.FS

var notificationSubjects = text.Must(text.New("notification subjects").ParseFS(notificationMailFiles, "notification_mail/subjects.txt"))

var emailTemplates = template.Must(template.New("notification").Funcs(template.FuncMap{
	// The layout invokes this only with literal Outlook conditional comments from the embedded file.
	"layoutComment": func(markup string) template.HTML { return template.HTML(markup) }, // #nosec G203 -- static template source
}).ParseFS(notificationMailFiles, "notification_mail/*.html"))
