package kind

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"strings"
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
	template     string
	title        string
	emailSubject string
	body         string
	space        bool
}

func init() {
	registerNotice("platform_admin_user_profile_created", platformNoticeRecipients("users-admin"),
		notice{template: "registration", emailSubject: "New user registration on Alkemio: ", title: "New user registered",
			body: "A new user profile has been created on the platform"})
	registerNotice("signup_welcome", verifiedUserRecipients,
		notice{template: "welcome", emailSubject: "Alkemio - Registration successful!", title: "Welcome to Alkemio",
			body: "Your account has been created successfully"})
	registerNotice("password_changed", noticeSubjectRecipients,
		notice{template: "password", emailSubject: "Security alert: your Alkemio password was changed"})
	registerNotice("second_factor_changed", noticeSubjectRecipients,
		notice{template: "second_factor", emailSubject: "Security alert: two-step verification on your Alkemio account was changed"})
	registerNotice("platform_admin_space_created", platformNoticeRecipients("support", "license-manager"),
		notice{template: "space", emailSubject: "New space created - ", title: "New space: ", space: true})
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
				if spec.space {
					timestamp = fact.OccurredAt
				}
				content.Date = timestamp.UTC().Format("02/01/2006, 15:04:05 UTC")
				render = renderNotice(event, spec, content, origin)
			}
			return render(ctx, input)
		}, nil
	})})
}

func renderNotice(event OutboxEvent, spec notice, common noticeCopy, origin string) NotificationRenderer {
	refs := map[string][]uuid.UUID{"actors": {event.AggregateID}}
	title, body, path, subject := spec.title, spec.body, "/", spec.emailSubject
	if spec.space {
		title, body, path = title+common.Subject.DisplayName, common.Author.DisplayName+" created a new space", common.Subject.Path
		refs["actors"], refs["spaces"] = []uuid.UUID{common.ActorID}, []uuid.UUID{event.AggregateID}
	}
	if spec.space || spec.template == "registration" {
		subject += common.Subject.DisplayName
	}
	return renderLiveNotice(origin, liveNotice{title, body, path, spec.template}, liveNoticeMail{noticeCopy: common, EmailSubject: subject}, refs)
}

func emailNotice(name, subject string, data noticeCopy) (json.RawMessage, error) {
	return renderNotificationEmail(name, subject, data.ReplyTo, data)
}

func renderNotificationEmail(name, subject, replyTo string, data any) (json.RawMessage, error) {
	var message bytes.Buffer
	subject = strings.NewReplacer("\r", " ", "\n", " ").Replace(subject)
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

var emailTemplates = template.Must(template.New("notification").Parse(`
{{define "chat_message"}}<p>Hi {{.FirstName}},</p>
<p><b>{{.Author.DisplayName}}</b> {{.Action}} <a href="{{.SubjectURL}}">{{.Subject.DisplayName}}</a>.</p>
<pre>{{.Message}}</pre><p><a href="{{.SubjectURL}}">HAVE A LOOK!</a></p>{{template "footer" .}}{{end}}
{{define "chat_digest"}}<p>Hi {{.FirstName}},</p>
<p>{{.Subject.DisplayName}} on Alkemio.</p><ul>
{{range .UnreadRooms}}<li><a href="{{$.SubjectURL}}/?chat={{.ID}}">{{.Name}}</a> ({{.Count}})</li>{{end}}
</ul>{{template "footer" .}}{{end}}
{{define "user_contact"}}<p>Hi {{.FirstName}},</p><p>{{.Author.DisplayName}} has sent you a message:</p>
<pre><i>{{.Message}}</i></pre>{{if .ReplyTo}}<p>You can reply to this email to communicate directly with {{.Author.FirstName}}. Please note that your email address will become visible to the recipient.</p>{{end}}{{template "footer" .}}{{end}}
{{define "organization_contact"}}<p>Hi {{.FirstName}},</p><p><b>{{.Author.DisplayName}}</b> sent a message to {{.Subject.DisplayName}}:</p>
<pre><i>{{.Message}}</i></pre>{{if .ReplyTo}}<p>You can reply to this email to respond directly to {{.Author.FirstName}}. Please keep in mind that this way, your email address will become visible. If you prefer to communicate through Alkemio, click on the envelope icon on {{.Author.DisplayName}}'s profile.</p>{{end}}{{template "footer" .}}{{end}}
{{define "contact_confirmation"}}<p>Hi {{.FirstName}},</p><p>You have sent the following message to <b>{{.Subject.DisplayName}}</b>:</p>
<pre><i>{{.Message}}</i></pre>{{template "footer" .}}{{end}}

{{define "footer"}}{{if .Preferences}}<p>Would you like to change your notification preferences? Change the settings <a href="{{.Preferences}}">here</a>.</p>{{end}}{{end}}
{{define "welcome"}}
<p>Dear {{.Subject.FirstName}},</p>
<p>Welcome aboard the Alkemio platform! Your account creation was a success — congratulations! 🎉 Perhaps you have already explored the platform, but let’s ensure you are fully equipped to dive in with the links below.</p>
<p>🌐 <a href="https://alkem.io/home"><b>Find Spaces</b>: At Alkemio, users collaborate within Spaces. If you are looking for a particular Space, use the search functionality on your Dashboard</a>.</p>
<p>🚀 <a href="https://alkem.io/welcome-space"><b>Explore the possibilities</b>: Take a peek at our Welcome Space — it’s an open Space for you to explore the platform's structure and functionality.</a></p>
<p>📸 <a href="{{.SubjectURL}}"><b>Personalize Your Profile</b>: Add a friendly photo to your profile so fellow users can put a face to your name.</a></p>
<p>💌 <a href="mailto:community@alkem.io"><b>Need Assistance?</b>: Whether you’re keen on starting your own Space or require support, our Community team is here for you. Reach out anytime at <b>community@alkem.io</b></a>.</p>
<p><a href="https://welcome.alkem.io">❔ <b>Learn More</b>: For additional details about Alkemio, check out our website</a>.</p>
<p>We are looking forward to seeing your interactions and contributions!</p>
<p>Warm regards,</p><p>The Alkemio Team 🌟</p>{{template "footer" .}}{{end}}
{{define "password"}}
<p>Hi{{if .FirstName}} {{.FirstName}}{{end}},</p>
<p>The password for your Alkemio account was changed on {{.Date}}.</p>
<p>If you made this change, there's nothing else you need to do.</p>
<p>If you did not change your password, your account may be compromised.
Please reset your password immediately and contact Alkemio support so we can help you secure your account.</p>{{template "footer" .}}{{end}}
{{define "second_factor"}}
<p>Hi{{if .FirstName}} {{.FirstName}}{{end}},</p>
<p>Two-step verification on your Alkemio account was changed on {{.Date}}.</p>
<p>If you did this, or asked Alkemio support to, there's nothing else you need to do.</p>
<p>If your password no longer works, use "Forgot your password?" on the sign-in page.</p>
<p>If you did not do this, your account may be compromised: please contact Alkemio support.</p>{{template "footer" .}}{{end}}
{{define "registration"}}
<p>Hi {{.FirstName}},</p>
<p>{{.Subject.DisplayName}} registered on Alkemio with the following email address: {{.Subject.Email}}.</p>
<p><a href="{{.SubjectURL}}">Have a look at {{.Subject.DisplayName}}'s profile</a></p>{{template "footer" .}}{{end}}
{{define "space"}}
<p>Hi {{.FirstName}},</p>
<p><b>{{.Author.DisplayName}}</b> created a new space "<a href="{{.SubjectURL}}">{{.Subject.DisplayName}}</a>" on {{.Date}}.</p>
<p><a href="{{.SubjectURL}}">HAVE A LOOK!</a></p>{{template "footer" .}}{{end}}
{{define "invitation"}}
<p>Hi {{.FirstName}},</p>
<p><a href="{{.AuthorURL}}">{{.Author.FirstName}}</a> has invited you to join {{.Subject.DisplayName}}.</p>
<pre><i>{{.Message}}</i></pre>
<p><a href="{{.SubjectURL}}">click here to accept or decline</a></p>{{end}}
{{define "organization_email_invitation"}}
<p><a href="{{.AuthorURL}}">{{.Author.DisplayName}}</a> has invited you to associate with {{.Subject.DisplayName}}.</p>
<p>Offered roles: {{.Roles}}</p>
{{if .Message}}<pre><i>{{.Message}}</i></pre>{{end}}
<p><a href="{{.SubjectURL}}">Review the invitation</a></p>{{end}}
`))
