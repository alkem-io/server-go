package kind

import (
	"bytes"
	"context"
	"encoding/json"
	html "html/template"
	text "text/template"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type liveNoticeMail struct {
	noticeCopy
	Origin, ScopeType, ItemType, Role, Emoji string
	EmailSubject, ResponseVisibility         string
	Scope, Target, Item                      NotificationFace
	Ancestors                                []NotificationFace
	Spaces                                   []NotificationFace
	Calendar                                 NotificationCalendar
	Withheld                                 []string
	OldEmail, NewEmail, MaskedEmail, Reason  string
	Approver                                 *emailNoticeApprover
	SelfInitiated, NoPreferencesLink         bool
	PushTag, Outcome                         string
	RoleChanges                              *notificationRoleChanges
	Support                                  bool
}

type notificationRoleChanges struct {
	Added   []string `json:"added"`
	Removed []string `json:"removed"`
}

type NotificationCalendar struct {
	Type, When, End, Location, Google, Outlook, ICS string
}

type liveNotice struct {
	title, body, path, email string
}

func renderLiveNotice(origin string, notice liveNotice, content liveNoticeMail, refs map[string][]uuid.UUID) NotificationRenderer {
	content.Origin = origin
	return func(_ context.Context, input NotificationRenderInput) (json.RawMessage, error) {
		switch input.Channel {
		case "inapp":
			return json.Marshal(struct {
				Refs        map[string][]uuid.UUID   `json:"refs"`
				Emoji       string                   `json:"emoji,omitempty"`
				RoleChanges *notificationRoleChanges `json:"role_changes,omitempty"`
				Outcome     string                   `json:"outcome,omitempty"`
			}{refs, content.Emoji, content.RoleChanges, content.Outcome})
		case "push":
			push := map[string]string{"title": notice.title, "body": notice.body, "url": notice.path}
			if content.PushTag != "" {
				push["tag"] = content.PushTag
			}
			return json.Marshal(push)
		case "email":
			data := content
			data.FirstName, data.Support = input.FirstName, input.Recipient == nil
			if input.ProfilePath != nil && !data.NoPreferencesLink {
				data.Preferences = origin + *input.ProfilePath + "/settings/notifications"
			}
			if data.EmailSubject == "" {
				var subject bytes.Buffer
				if err := notificationSubjects.ExecuteTemplate(&subject, notice.email, data); err != nil {
					return nil, err
				}
				data.EmailSubject = subject.String()
			}
			return renderNotificationEmail(notice.email, data.EmailSubject, data.ReplyTo, data)
		}
		return nil, domain.ErrInvalid
	}
}

// The subjects and copy follow the matching legacy mail templates (notifications@4ac1aa7).
var notificationSubjects = text.Must(text.New("legacy_subjects").Parse(`{{define "email_changed_old"}}Security alert: your Alkemio login email was changed{{end}}
{{define "email_changed_new"}}Your Alkemio login email address was updated{{end}}
{{define "email_changed_admin"}}Email change on Alkemio: {{.Subject.DisplayName}}{{end}}
{{define "email_changed_space_admin"}}{{if eq (len .Spaces) 1}}{{(index .Spaces 0).DisplayName}}: {{end}}Login email change for {{.Subject.DisplayName}}{{end}}
{{define "profile_removed"}}` + profileRemovedSubject + `{{end}}
{{define "space_joined"}}{{.Scope.DisplayName}} - Welcome to the Community!{{end}}
{{define "space_application_declined"}}{{.Author.DisplayName}} declined your application for {{.Scope.DisplayName}}{{end}}
{{define "associate_application_decided"}}Your application to associate with {{.Scope.DisplayName}} was {{.Action}}{{end}}
{{define "associate_invitation_decided"}}{{.Target.DisplayName}} {{.Action}} the invitation to associate with {{.Scope.DisplayName}}{{end}}
{{define "user_invitation_decided"}}{{.Target.DisplayName}} {{.Action}} the invitation to {{.Scope.DisplayName}}{{end}}
{{define "organization_invitation_decided"}}{{template "user_invitation_decided" .}}{{end}}
{{define "vc_invitation_declined"}}{{.Author.DisplayName}} declined your invitation{{end}}
{{define "global_role"}}Global role change on Alkemio: {{.Subject.DisplayName}} - {{.Action}}{{end}}
{{define "forum_created"}}New discussion created: {{.Subject.DisplayName}}{{end}}
{{define "reaction"}}{{.Author.DisplayName}} reacted {{.Action}} to your Post "{{.Subject.DisplayName}}" in {{.Scope.DisplayName}}{{end}}
{{define "poll_owner_vote"}}{{.Scope.DisplayName}}: {{.Author.DisplayName}} voted on your poll{{end}}
{{define "poll_other_vote"}}{{.Scope.DisplayName}}: {{.Author.DisplayName}} also voted on "{{.Subject.DisplayName}}"{{end}}
{{define "poll_edited"}}{{.Scope.DisplayName}}: A poll you voted on was updated{{end}}
{{define "poll_affected"}}{{.Scope.DisplayName}}: Your vote on "{{.Subject.DisplayName}}" was affected{{end}}
{{define "organization_mention"}}{{.Author.DisplayName}} mentioned {{.Target.DisplayName}} in a comment on Alkemio{{end}}
{{define "organization_invited_to_space"}}Invitation for {{.Target.DisplayName}} to join {{.Scope.DisplayName}}{{end}}
{{define "organization_joined_space"}}{{.Target.DisplayName}} has joined {{.Scope.DisplayName}}{{end}}
{{define "organization_associate_application"}}{{.Target.DisplayName}} applied to associate with {{.Scope.DisplayName}}{{end}}
{{define "organization_admin_associate_joined"}}{{.Target.DisplayName}} has joined {{.Scope.DisplayName}}{{end}}
{{define "forum_comment"}}New comment on discussion: {{.Subject.DisplayName}}{{end}}
{{define "membership_requested"}}{{.Scope.DisplayName}}: Application from {{.Target.FirstName}}{{end}}
{{define "member_joined"}}{{.ItemType}} "{{.Target.DisplayName}}" joined {{.Scope.DisplayName}}{{end}}
{{define "admin_contribution"}}{{.Scope.DisplayName}}: New {{.ItemType}} contribution created by {{.Author.FirstName}}{{end}}
{{define "contribution"}}{{template "admin_contribution" .}}, have a look!{{end}}
{{define "form"}}{{.Scope.DisplayName}} - New Form response to "{{.Subject.DisplayName}}"{{end}}
{{define "form_receipt"}}{{.Scope.DisplayName}} - Your response to "{{.Subject.DisplayName}}" was received{{end}}
{{define "contribution_comment"}}{{.Scope.DisplayName}} - New comment received on the Post "{{.Item.DisplayName}}", have a look!{{end}}
{{define "callout_comment"}}{{.Scope.DisplayName}} - New comment received on the {{.ItemType}} "{{.Subject.DisplayName}}" by {{.Author.FirstName}}, have a look!{{end}}
{{define "publication"}}{{.Scope.DisplayName}} - New {{.ItemType}} is published "{{.Subject.DisplayName}}", have a look!{{end}}
{{define "calendar"}}New {{.Calendar.Type}} scheduled in {{.Scope.DisplayName}}{{end}}
{{define "calendar_comment"}}New comment on {{.Calendar.Type}}: {{.Subject.DisplayName}}{{end}}
{{define "invitation_received"}}Invitation to join {{.Scope.DisplayName}}{{end}}
{{define "user_membership_organization_associate_invitation_received"}}You are invited to associate with {{.Scope.DisplayName}}{{end}}
{{define "vc_invited"}}Invitation for Virtual Contributor to join {{.Scope.DisplayName}}{{end}}
`))

// Register the named bodies in the existing MIME encoder's template set and reuse its footer.
var _ = html.Must(emailTemplates.Parse(`{{define "live_greeting"}}{{if .FirstName}}<p>Hi {{.FirstName}},</p>{{else}}<p>Hello,</p>{{end}}{{end}}
{{define "live_action"}}<p><a href="{{.SubjectURL}}">HAVE A LOOK!</a></p>{{template "footer" .}}{{end}}
{{define "live_message"}}{{if .Message}}<pre><i>{{.Message}}</i></pre>{{end}}{{end}}
{{define "email_change_actor"}}<p>This change was made by {{if .SelfInitiated}}you{{else}}a platform administrator{{end}}.</p>{{end}}
{{define "email_change_support"}}<p>If you did not expect this change, please contact Alkemio support so we can help you secure your account.</p>{{template "footer" .}}{{end}}
{{define "email_changed_old"}}{{template "live_greeting" .}}
<p>The login email address for your Alkemio account was changed on {{.Date}}.</p>
{{template "email_change_actor" .}}<p>The new login email address is {{.MaskedEmail}}.</p>{{template "email_change_support" .}}{{end}}
{{define "email_changed_new"}}{{template "live_greeting" .}}
<p>This email address ({{.NewEmail}}) is now the login email for your Alkemio account, effective {{.Date}}.</p>
{{template "email_change_actor" .}}<p><a href="{{.SubjectURL}}">Log in to Alkemio</a></p>{{template "email_change_support" .}}{{end}}
{{define "email_changed_admin"}}{{template "live_greeting" .}}
<p>A user's login email address was changed on Alkemio.</p>
<p>User: {{.Subject.DisplayName}}<br>
Previous email: {{.OldEmail}}<br>New email: {{.NewEmail}}<br>Changed on: {{.Date}}<br>
Initiated by: {{.Author.DisplayName}}{{if .SelfInitiated}} (the user themselves){{end}}
{{with .Approver}}<br>Authorized by: {{.Name}} ({{.Role}}{{with .Organization}}, {{.}}{{end}}){{end}}
{{if .Reason}}<br>Reason: {{.Reason}}{{end}}</p>{{template "footer" .}}{{end}}
{{define "email_changed_space_admin"}}{{template "live_greeting" .}}
{{if eq (len .Spaces) 1}}{{with index .Spaces 0}}<p>You're an admin or lead of the {{.Type}} <a href="{{$.Origin}}{{.Path}}">{{.DisplayName}}</a>.{{end}} The login email of <b>{{.Subject.DisplayName}}</b>, a member there, was changed on Alkemio.</p>
{{else}}<p>The login email of <b>{{.Subject.DisplayName}}</b>, a member of the following spaces where you're an admin or lead, was changed on Alkemio.</p>
<ul>{{range .Spaces}}<li><a href="{{$.Origin}}{{.Path}}">{{.DisplayName}}</a></li>{{end}}</ul>{{end}}
<p>User: {{.Subject.DisplayName}}<br>Previous email: {{.OldEmail}}<br>New email: {{.NewEmail}}<br>Changed on: {{.Date}}<br>
Initiated by: {{.Author.DisplayName}}{{if .SelfInitiated}} (the user themselves){{else}} (a platform administrator){{end}}</p>{{template "footer" .}}{{end}}
{{define "profile_removed"}}<p>Hi{{if .FirstName}} {{.FirstName}}{{end}}, {{.Message}}</p>{{template "footer" .}}{{end}}
{{define "space_joined"}}{{template "live_greeting" .}}
<p>Thank you for joining <a href="{{.SubjectURL}}">{{.Scope.DisplayName}}</a>! You can now start contributing to the various posts and whiteboards, further deepen your knowledge about this topic, and connect with other Contributors.</p>
{{template "live_action" .}}{{end}}
{{define "outcome_action"}}<p><a href="{{.SubjectURL}}">Have a look</a></p>{{template "footer" .}}{{end}}
{{define "space_application_declined"}}{{template "live_greeting" .}}
<p><a href="{{.AuthorURL}}">{{.Author.FirstName}}</a> declined your application for {{.Scope.DisplayName}}.</p>{{template "outcome_action" .}}{{end}}
{{define "associate_application_decided"}}{{template "live_greeting" .}}
<p>Your application to associate with <a href="{{.SubjectURL}}">{{.Scope.DisplayName}}</a> was {{.Action}}.</p>{{template "outcome_action" .}}{{end}}
{{define "associate_invitation_decided"}}{{template "live_greeting" .}}
<p><a href="{{.Origin}}{{.Target.Path}}">{{.Target.DisplayName}}</a> {{.Action}} the invitation to associate with <a href="{{.Origin}}{{.Scope.Path}}">{{.Scope.DisplayName}}</a>.</p>
{{range .Withheld}}<p>The {{.}} role could not be granted.</p>{{end}}{{template "outcome_action" .}}{{end}}
{{define "user_invitation_decided"}}{{template "live_greeting" .}}
<p><a href="{{.Origin}}{{.Target.Path}}">{{.Target.DisplayName}}</a> {{.Action}} the invitation to join <a href="{{.Origin}}{{.Scope.Path}}">{{.Scope.DisplayName}}</a>.</p>{{template "outcome_action" .}}{{end}}
{{define "organization_invitation_decided"}}{{template "live_greeting" .}}
<p><a href="{{.AuthorURL}}">{{.Author.FirstName}}</a> {{.Action}} the invitation of <a href="{{.Origin}}{{.Target.Path}}">{{.Target.DisplayName}}</a> to join <a href="{{.Origin}}{{.Scope.Path}}">{{.Scope.DisplayName}}</a>.</p>{{template "outcome_action" .}}{{end}}
{{define "vc_invitation_declined"}}{{template "live_greeting" .}}
<p><a href="{{.AuthorURL}}">{{.Author.FirstName}}</a> declined your invitation of their Virtual Contributor <a href="{{.Origin}}{{.Target.Path}}">{{.Target.DisplayName}}</a> to join <a href="{{.Origin}}{{.Scope.Path}}">{{.Scope.DisplayName}}</a>.</p>{{template "outcome_action" .}}{{end}}
{{define "global_role"}}{{template "live_greeting" .}}
<p>{{.Subject.DisplayName}} - {{.Action}}.</p>
<p>Action carried out by: {{.Author.DisplayName}}.</p>{{template "footer" .}}{{end}}
{{define "forum_created"}}{{template "live_greeting" .}}
<p><b>{{.Author.FirstName}}</b> created a new post in the Alkemio Forum: "<a href="{{.SubjectURL}}">{{.Subject.DisplayName}}</a>"</p>{{template "live_action" .}}{{end}}
{{define "reaction"}}{{template "live_greeting" .}}
<p><b>{{.Author.DisplayName}}</b> reacted {{.Action}} to your Post: <a href="{{.SubjectURL}}">{{.Subject.DisplayName}}</a>.</p>
<p><a href="{{.SubjectURL}}">VIEW POST</a></p>{{template "footer" .}}{{end}}
{{define "poll_owner_vote"}}{{template "live_greeting" .}}
<p><b>{{.Author.DisplayName}}</b> voted on your poll <b>"{{.Subject.DisplayName}}"</b> in <a href="{{.Origin}}{{.Scope.Path}}">{{.Scope.DisplayName}}</a>.</p>
<p><a href="{{.SubjectURL}}">View poll</a></p>{{template "footer" .}}{{end}}
{{define "poll_other_vote"}}{{template "live_greeting" .}}
<p><b>{{.Author.DisplayName}}</b> voted on a poll you also voted on: <b>"{{.Subject.DisplayName}}"</b> in <a href="{{.Origin}}{{.Scope.Path}}">{{.Scope.DisplayName}}</a>.</p>
<p><a href="{{.SubjectURL}}">View poll</a></p>{{template "footer" .}}{{end}}
{{define "poll_edited"}}{{template "live_greeting" .}}
<p>The poll <b>"{{.Subject.DisplayName}}"</b> in <a href="{{.Origin}}{{.Scope.Path}}">{{.Scope.DisplayName}}</a> has been updated. You may want to review the changes.</p>
<p><a href="{{.SubjectURL}}">Review poll</a></p>{{template "footer" .}}{{end}}
{{define "poll_affected"}}{{template "live_greeting" .}}
<p>Your vote on the poll <b>"{{.Subject.DisplayName}}"</b> in <a href="{{.Origin}}{{.Scope.Path}}">{{.Scope.DisplayName}}</a> was affected by a change to the poll options. You may need to re-vote.</p>
<p><a href="{{.SubjectURL}}">Review and re-vote</a></p>{{template "footer" .}}{{end}}
{{define "organization_mention"}}{{template "live_greeting" .}}
<p><b>{{.Author.DisplayName}}</b> mentioned '{{.Target.DisplayName}}' in a comment on <a href="{{.SubjectURL}}">'{{.Subject.DisplayName}}'</a>:</p>
{{template "live_message" .}}{{template "live_action" .}}{{end}}
{{define "organization_invited_to_space"}}{{template "live_greeting" .}}
{{if .Support}}<p><b>This invitation was sent to platform support because {{.Target.DisplayName}} has no administrators to receive it.</b></p>{{end}}
<p><a href="{{.AuthorURL}}">{{.Author.FirstName}}</a> has invited <a href="{{.Origin}}{{.Target.Path}}">{{.Target.DisplayName}}</a> to join <a href="{{.Origin}}{{.Scope.Path}}">{{.Scope.DisplayName}}</a> as {{.Role}}.</p>
{{if .Ancestors}}<p>Accepting joins: {{range $index, $entry := .Ancestors}}{{if $index}}, {{end}}<a href="{{$.Origin}}{{$entry.Path}}">{{$entry.DisplayName}}</a>{{end}}, <a href="{{.Origin}}{{.Scope.Path}}">{{.Scope.DisplayName}}</a>.</p>{{end}}
{{template "live_message" .}}
{{if .Support}}
<p>Only an administrator of {{.Target.DisplayName}} can answer this invitation — platform administrators cannot accept or decline it on the organisation's behalf. To unblock it, assign an administrator to the organisation, who can then respond from the organisation's Invitations tab. If the invitation should not stand, the inviting Space admin can revoke it.</p>
<p><a href="{{.Origin}}{{.Target.Path}}">View {{.Target.DisplayName}}</a></p>
{{else}}<p><a href="{{.SubjectURL}}">Review the invitation</a></p>{{end}}{{template "footer" .}}{{end}}
{{define "organization_joined_space"}}{{template "live_greeting" .}}
<p><a href="{{.Origin}}{{.Target.Path}}">{{.Target.DisplayName}}</a> is now a member of <a href="{{.Origin}}{{.Scope.Path}}">{{.Scope.DisplayName}}</a>{{if .Author.DisplayName}}, after <a href="{{.AuthorURL}}">{{.Author.DisplayName}}</a> accepted the invitation{{end}}. No further action is needed from you.</p>
<p><a href="{{.Origin}}{{.Scope.Path}}">Visit the Space</a></p>{{template "footer" .}}{{end}}
{{define "organization_associate_application"}}{{template "live_greeting" .}}
{{if .Support}}<p><b>This organisation currently has no administrators.</b></p>{{end}}
<p><a href="{{.Origin}}{{.Target.Path}}">{{.Target.DisplayName}}</a> applied to associate with <a href="{{.Origin}}{{.Scope.Path}}">{{.Scope.DisplayName}}</a>.</p>
{{template "live_message" .}}<p><a href="{{.SubjectURL}}">Review the application</a></p>{{template "footer" .}}{{end}}
{{define "organization_admin_associate_joined"}}{{template "live_greeting" .}}
<p><a href="{{.Origin}}{{.Target.Path}}">{{.Target.DisplayName}}</a> has joined <a href="{{.Origin}}{{.Scope.Path}}">{{.Scope.DisplayName}}</a> as an associate. No further action is needed from you.</p>
<p><a href="{{.SubjectURL}}">Have a look</a></p>{{template "footer" .}}{{end}}
{{define "forum_comment"}}{{template "live_greeting" .}}
<p>A new comment has been added to <a href="{{.SubjectURL}}">{{.Subject.DisplayName}}</a>, the discussion you created in the Alkemio Forum.</p>{{template "live_action" .}}{{end}}
{{define "membership_requested"}}{{template "live_greeting" .}}
<p>We have received an application from <b>{{.Target.DisplayName}}</b> for the {{.ScopeType}} <a href="{{.Origin}}{{.Scope.Path}}">{{.Scope.DisplayName}}</a>, of which you are an admin.</p>
<p><a href="{{.SubjectURL}}">Review {{.Target.FirstName}}'s application</a></p>
<p>Have a look at {{.Target.FirstName}}'s profile <a href="{{.Origin}}{{.Target.Path}}">here</a>.</p>{{template "footer" .}}{{end}}
{{define "member_joined"}}{{template "live_greeting" .}}
<p>The {{.ItemType}} <b>{{.Target.DisplayName}}</b> has joined <a href="{{.Origin}}{{.Scope.Path}}">{{.Scope.DisplayName}}</a>, of which you are an admin.</p>
<p><a href="{{.Origin}}{{.Target.Path}}">Have a look at {{.Target.DisplayName}}'s profile</a></p>{{template "footer" .}}{{end}}
{{define "admin_contribution"}}{{template "live_greeting" .}}
<p><b>{{.Author.FirstName}}</b> created a new {{.ItemType}} contribution: "<a href="{{.SubjectURL}}">{{.Item.DisplayName}}</a>" in {{.Scope.DisplayName}}, of which you are an admin.</p>{{template "live_action" .}}{{end}}
{{define "contribution"}}{{template "live_greeting" .}}
<p><b>{{.Author.FirstName}}</b> created a new {{.ItemType}} contribution: "<a href="{{.SubjectURL}}">{{.Item.DisplayName}}</a>".</p>{{template "live_action" .}}{{end}}
{{define "form"}}{{template "live_greeting" .}}
<p><b>{{.Author.DisplayName}}</b> responded to the Form "<a href="{{.SubjectURL}}">{{.Subject.DisplayName}}</a>" in {{.Scope.DisplayName}}.</p>{{template "live_action" .}}{{end}}
{{define "form_receipt"}}{{template "live_greeting" .}}
<p>We received your response to "<a href="{{.SubjectURL}}">{{.Subject.DisplayName}}</a>" in {{.Scope.DisplayName}} on {{.Date}}.</p>
<p>{{if eq .ResponseVisibility "members"}}Members of {{.Scope.DisplayName}} can read your response{{else if eq .ResponseVisibility "admins"}}Only the admins of {{.Scope.DisplayName}} can read your response{{else}}This form is set to show responses to their authors{{end}}.</p>
<p>You can view or withdraw your response at any time.</p>{{template "live_action" .}}{{end}}
{{define "contribution_comment"}}{{template "live_greeting" .}}
<p><b>{{.Author.FirstName}}</b> commented on the post titled: <a href="{{.SubjectURL}}">{{.Item.DisplayName}}</a>.</p>{{template "live_action" .}}{{end}}
{{define "callout_comment"}}{{template "live_greeting" .}}
<p><b>{{.Author.FirstName}}</b> commented on the {{.ItemType}} titled: <a href="{{.SubjectURL}}">{{.Subject.DisplayName}}</a>.</p>{{template "live_action" .}}{{end}}
{{define "publication"}}{{template "live_greeting" .}}
<p><b>{{.Author.FirstName}}</b> published a new {{.ItemType}} in {{.ScopeType}}: "{{.Scope.DisplayName}}", with name: "<a href="{{.SubjectURL}}">{{.Subject.DisplayName}}</a>".</p>{{template "live_action" .}}{{end}}
{{define "calendar"}}{{template "live_greeting" .}}
<p><a href="{{.AuthorURL}}">{{.Author.DisplayName}}</a> scheduled a new {{.Calendar.Type}} in the <a href="{{.Origin}}{{.Scope.Path}}">{{.Scope.DisplayName}}</a> calendar: <b>{{.Subject.DisplayName}}</b></p>
<p><b>When:</b> {{.Calendar.When}}{{if .Calendar.End}} - {{.Calendar.End}}{{end}}</p>
{{if .Calendar.Location}}<p><b>Where:</b> {{.Calendar.Location}}</p>{{end}}
<p><a href="{{.SubjectURL}}">Have a look</a></p>
<p>Add to your calendar: <b><a href="{{.Origin}}{{.Calendar.ICS}}">Apple Calendar and Others (iCal File)</a></b> | <b><a href="{{.Calendar.Google}}">Google Calendar</a></b> | <b><a href="{{.Calendar.Outlook}}">Outlook</a></b></p>{{template "footer" .}}{{end}}
{{define "calendar_comment"}}{{template "live_greeting" .}}
<p><a href="{{.AuthorURL}}">{{.Author.DisplayName}}</a> commented on <b>{{.Subject.DisplayName}}</b> in the <a href="{{.Origin}}{{.Scope.Path}}">{{.Scope.DisplayName}}</a> calendar.</p>
<p><a href="{{.SubjectURL}}">Have a look</a></p>{{template "footer" .}}{{end}}
{{define "invitation_received"}}{{template "live_greeting" .}}
<p><a href="{{.AuthorURL}}">{{.Author.FirstName}}</a> has invited you to join {{.Scope.DisplayName}}.</p>
{{template "live_message" .}}<p><a href="{{.SubjectURL}}">click here to accept or decline</a></p>{{template "footer" .}}{{end}}
{{define "user_membership_organization_associate_invitation_received"}}{{template "live_greeting" .}}
<p><a href="{{.AuthorURL}}">{{.Author.DisplayName}}</a> has invited you to associate with <a href="{{.Origin}}{{.Scope.Path}}">{{.Scope.DisplayName}}</a> as {{.Role}}.</p>
{{template "live_message" .}}<p><a href="{{.SubjectURL}}">Respond to the invitation</a></p>{{template "footer" .}}{{end}}
{{define "vc_invited"}}{{template "live_greeting" .}}
<p><a href="{{.AuthorURL}}">{{.Author.DisplayName}}</a> has invited your Virtual Contributor <a href="{{.Origin}}{{.Target.Path}}">{{.Target.DisplayName}}</a> to join <a href="{{.Origin}}{{.Scope.Path}}">{{.Scope.DisplayName}}</a>.</p>
{{template "live_message" .}}<p><a href="{{.Origin}}">Please visit the platform to accept or decline</a></p>{{template "footer" .}}{{end}}
`))
