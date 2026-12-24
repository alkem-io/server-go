package kind

import (
	"cmp"
	"context"
	"slices"

	"github.com/google/uuid"
)

type MembershipNotificationSource struct {
	ResourceType, ScopeType, TargetType, Message, RequestState, RequestKind string
	TargetParent                                                            uuid.UUID
	Administered, Ancestors                                                 []uuid.UUID
	RequestExpired                                                          bool
}

type membershipNoticeFact struct {
	Request     *uuid.UUID     `json:"request_id"`
	Direction   string         `json:"direction"`
	Origin      string         `json:"origin"`
	Roles       []string       `json:"roles"`
	RequestKind string         `json:"request_kind"`
	State       string         `json:"state"`
	Withheld    []WithheldRole `json:"withheld_roles"`
	Authoring   bool           `json:"authoring"`
	Attribution struct {
		Effective uuid.UUID `json:"effective"`
		Invitee   uuid.UUID `json:"invitee"`
		Member    uuid.UUID `json:"member"`
	} `json:"attribution"`
}

type membershipNoticeSource struct {
	membershipNoticeFact
	MembershipNotificationSource
	Scope, Target uuid.UUID
}

type membershipRecipients func(membershipNoticeSource) NotificationAudience
type membershipRender func(membershipNoticeSource, string, map[uuid.UUID]NotificationFace) (NotificationRenderer, error)

func init() {
	registerMembership("membership_requested", onMembership("space", "", "inbound", "", membershipAdmins), requestCopy("membership_requested", "admin", "New application for {scope}", "A new application has been submitted"))
	registerMembership("member_joined", onMembership("space", "", "", "direct", func(s membershipNoticeSource) NotificationAudience {
		return recipientsAt(s.Scope, "admin").users().except(s.Attribution.Effective).exceptPush(s.Target)
	}), requestCopy("member_joined", "admin", "New member in {scope}", "{target} joined your space"))
	registerMembership("organization_associate_application", onMembership("organization", "", "inbound", "", associateAdmins),
		requestCopy("organization_associate_application", "admin", "{target} applied to associate", "{target} applied to associate with your organisation"))
	registerMembership("organization_admin_associate_joined", onMembership("organization", "", "", "direct", associateAdmins),
		requestCopy("organization_admin_associate_joined", "admin", "{target} joined the organisation", "{target} is now an associate of your organisation"))
	registerMembership("invitation_received", onMembership("space", "user", "outbound", "", invitedUser),
		requestCopy("invitation_received", "", "Invitation to {scope}", "You have been invited to join a space"))
	registerMembership("user_membership_organization_associate_invitation_received", onMembership("organization", "user", "outbound", "", invitedUser),
		requestCopy("user_membership_organization_associate_invitation_received", "", "Invitation to associate with {scope}", "You have been invited to associate with an organisation"))
	registerMembership("vc_invited", onMembership("space", "virtual_contributor", "outbound", "", func(s membershipNoticeSource) NotificationAudience {
		return recipientsAt(s.TargetParent, "admin").users().exceptPush(s.Attribution.Effective)
	}), requestCopy("vc_invited", "", "New VC invitation", "A virtual contributor has been invited to {scope}"))
	registerMembership("organization_invited_to_space", invitedOrganization, organizationInvitationCopy)
	registerMembership("user_membership_space_community_joined", spaceMembershipRecipient, spaceMembershipCopy)
	registerMembership("user_membership_organization_associate_application_decided",
		onMembershipDecision("organization", "membership_application", func(s membershipNoticeSource) NotificationAudience {
			return recipientsNamed(s.Target).users()
		}), decisionCopy("associate_application_decided", ""))
	registerMembership("organization_admin_associate_invitation_response", onMembershipDecision("organization", "membership_invitation", membershipAdmins),
		decisionCopy("associate_invitation_decided", "/settings/associates"))
	registerMembership("space_admin_community_invitation_response", spaceInvitationAdmins, spaceInvitationOutcomeCopy)
}

func registerMembership(purpose string, recipients membershipRecipients, render membershipRender) {
	RegisterNotification(purpose, NotificationHandler{Resolve: resolveNotificationFact(func(ctx context.Context, event OutboxEvent, origin string, reads NotificationReads, fact membershipNoticeFact) (NotificationAudience, NotificationRenderer, error) {
		target := fact.Attribution.Member
		switch fact.Direction {
		case "outbound":
			target = fact.Attribution.Invitee
		case "inbound":
			target = fact.Attribution.Effective
		}
		if target == uuid.Nil || fact.Authoring {
			return NotificationAudience{}, nil, nil
		}
		source, err := readLiveNotificationSource(reads.Membership(ctx, event.AggregateID, fact.Request, target))
		if err != nil {
			return NotificationAudience{}, nil, err
		}
		if fact.Direction != "" && !source.pending(fact.Direction) || fact.State != "" && source.RequestKind != fact.RequestKind {
			return NotificationAudience{}, nil, ErrNotificationSourceRemoved
		}
		data := membershipNoticeSource{fact, source, event.AggregateID, target}
		audience := recipients(data)
		if !audience.hasRecipients() {
			return audience, nil, nil
		}
		faces, err := reads.Faces(ctx, append([]uuid.UUID{data.Scope, data.Target, fact.Attribution.Effective}, data.Ancestors...)...)
		if err != nil {
			return NotificationAudience{}, nil, err
		}
		renderer, err := render(data, origin, faces)
		return audience, renderer, err
	})})
}

func (s MembershipNotificationSource) pending(direction string) bool {
	if s.RequestExpired {
		return false
	}
	if direction == "inbound" {
		return s.RequestKind == "membership_application" && (s.RequestState == "new" || s.RequestState == "approving")
	}
	return s.RequestKind == "membership_invitation" && (s.RequestState == "invited" || s.RequestState == "accepting")
}

func onMembership(resource, target, direction, origin string, recipients membershipRecipients) membershipRecipients {
	return func(s membershipNoticeSource) NotificationAudience {
		return recipients(s).when(s.State == "" && s.ResourceType == resource && (target == "" || s.TargetType == target) &&
			s.Direction == direction && s.Origin == origin)
	}
}

func membershipAdmins(s membershipNoticeSource) NotificationAudience {
	return recipientsAt(s.Scope, "admin").users().exceptPush(s.Attribution.Effective)
}

func associateAdmins(s membershipNoticeSource) NotificationAudience {
	audience := membershipAdmins(s).except(s.Attribution.Effective, s.Target)
	audience.FallbackToSupport = s.Direction != "" && !slices.Contains(s.Administered, s.Scope)
	return audience
}

func invitedUser(s membershipNoticeSource) NotificationAudience {
	return recipientsNamed(s.Target).users().exceptPush(s.Attribution.Effective)
}

func invitedOrganization(s membershipNoticeSource) NotificationAudience {
	if s.State != "" || s.ResourceType != "space" || s.TargetType != "organization" {
		return NotificationAudience{}
	}
	audience := recipientsAt(s.Target, "admin").users()
	switch {
	case s.Direction == "outbound" && s.Origin == "":
		audience.FallbackToSupport = !slices.Contains(s.Administered, s.Target)
		return audience
	case s.Direction == "" && s.Origin == "invitation":
		return audience.except(s.Attribution.Effective).exceptPush(s.Attribution.Effective)
	default:
		return NotificationAudience{}
	}
}

func requestCopy(email, pathType, titlePattern, bodyPattern string) membershipRender {
	return func(s membershipNoticeSource, origin string, faces map[uuid.UUID]NotificationFace) (NotificationRenderer, error) {
		resource, target, fact, source := s.Scope, s.Target, s.membershipNoticeFact, s.MembershipNotificationSource
		author := fact.Attribution.Effective
		subject, found := faces[resource]
		if !found {
			return nil, ErrNotificationSourceRemoved
		}
		path := subject.Path
		switch pathType {
		case "organization":
			path = faces[target].Path + "/settings/invitations"
		case "admin":
			if source.ResourceType == "space" {
				path += "/settings/community"
			} else {
				path += "/settings/associates"
			}
		}
		emailPath := path
		if email == "invitation_received" {
			emailPath = "/home?dialog=invitations"
		}
		refs := map[string][]uuid.UUID{"actors": {author, target}, source.ResourceType + "s": {resource}}
		if pathType == "organization" {
			refs["organizations"] = []uuid.UUID{target}
		}
		if fact.Request != nil {
			refs["requests"] = []uuid.UUID{*fact.Request}
		}
		title := noticeNames(titlePattern, subject.DisplayName, faces[target].DisplayName)
		body := noticeNames(bodyPattern, subject.DisplayName, faces[target].DisplayName)
		mailContent := liveNoticeMail{noticeCopy: noticeCopy{Subject: subject, Author: faces[author], SubjectURL: origin + emailPath,
			AuthorURL: origin + faces[author].Path, Message: source.Message}, Scope: subject, Target: faces[target], ScopeType: source.ScopeType}
		mailContent.Role = "Member"
		if source.ResourceType == "organization" {
			mailContent.Role = "Associate"
		}
		for _, role := range fact.Roles {
			if label := offeredRoleLabels[role]; label != "" {
				mailContent.Role += " + " + label
			}
		}
		mailContent.ItemType = titleCase(source.TargetType)
		for _, ancestor := range source.Ancestors {
			mailContent.Ancestors = append(mailContent.Ancestors, faces[ancestor])
		}
		return renderLiveNotice(origin, liveNotice{title, body, path, email}, mailContent, refs), nil
	}
}

func organizationInvitationCopy(s membershipNoticeSource, origin string, faces map[uuid.UUID]NotificationFace) (NotificationRenderer, error) {
	if s.Origin == "invitation" {
		return requestCopy("organization_joined_space", "organization", "Welcome to {scope}", "{target} is now a member of {scope}")(s, origin, faces)
	}
	return requestCopy("organization_invited_to_space", "organization", "Invitation for {target} to join {scope}", "An admin invited {target} to join {scope}")(s, origin, faces)
}

var offeredRoleLabels = map[string]string{"lead": "Lead", "admin": "Admin", "owner": "Owner"}

func onMembershipDecision(resource, request string, recipients membershipRecipients) membershipRecipients {
	return func(s membershipNoticeSource) NotificationAudience {
		return recipients(s).when(s.State != "" && s.ResourceType == resource && s.membershipNoticeFact.RequestKind == request)
	}
}

func spaceMembershipRecipient(s membershipNoticeSource) NotificationAudience {
	request := s.membershipNoticeFact.RequestKind
	return recipientsNamed(s.Target).users().when(s.ResourceType == "space" && s.TargetType == "user" &&
		(request == "" || request == "membership_application" && s.State == "rejected"))
}

func spaceMembershipCopy(s membershipNoticeSource, origin string, faces map[uuid.UUID]NotificationFace) (NotificationRenderer, error) {
	if s.membershipNoticeFact.RequestKind == "" {
		return decisionCopy("space_joined", "")(s, origin, faces)
	}
	return decisionCopy("space_application_declined", "")(s, origin, faces)
}

func spaceInvitationAdmins(s membershipNoticeSource) NotificationAudience {
	return recipientsAt(s.Scope, "admin").users().except(s.Attribution.Effective).when(s.ResourceType == "space" && s.State != "" &&
		s.membershipNoticeFact.RequestKind == "membership_invitation" &&
		(s.TargetType == "user" || s.TargetType == "organization" || s.TargetType == "virtual_contributor" && s.State == "rejected"))
}

func spaceInvitationOutcomeCopy(s membershipNoticeSource, origin string, faces map[uuid.UUID]NotificationFace) (NotificationRenderer, error) {
	switch s.TargetType {
	case "user":
		return decisionCopy("user_invitation_decided", "/settings/community")(s, origin, faces)
	case "organization":
		return decisionCopy("organization_invitation_decided", "/settings/community")(s, origin, faces)
	default:
		return decisionCopy("vc_invitation_declined", "")(s, origin, faces)
	}
}

var membershipDecisionLabels = map[string]struct{ action, outcome string }{
	"rejected": {action: "declined", outcome: "declined"},
	"approved": {action: "approved", outcome: "accepted"},
}

// withheldCopy names the offered roles not given: the e-mail labels every one, and the in-app notice lists their role
// names on an organization only, as legacy (#392).
func withheldCopy(withheld []WithheldRole, organization bool) (labels, roles []string) {
	for _, role := range withheld {
		labels = append(labels, titleCase(role.Role))
		if organization {
			roles = append(roles, role.Role)
		}
	}
	return labels, roles
}

func decisionCopy(email, suffix string) membershipRender {
	return func(s membershipNoticeSource, origin string, faces map[uuid.UUID]NotificationFace) (NotificationRenderer, error) {
		resource, target, fact, source := s.Scope, s.Target, s.membershipNoticeFact, s.MembershipNotificationSource
		scope, recipient, author := faces[resource], faces[target], faces[fact.Attribution.Effective]
		if scope.DisplayName == "" || recipient.DisplayName == "" {
			return nil, ErrNotificationSourceRemoved
		}
		labels := membershipDecisionLabels[fact.State]
		outcome := cmp.Or(labels.action, fact.State)
		path := scope.Path + suffix
		content := liveNoticeMail{noticeCopy: noticeCopy{Subject: scope, Author: author, Action: outcome,
			SubjectURL: origin + path, AuthorURL: origin + author.Path}, Scope: scope, Target: recipient}
		switch {
		case fact.RequestKind == "membership_invitation", fact.RequestKind == "membership_application":
			content.Outcome = cmp.Or(labels.outcome, outcome)
		case fact.Origin == "direct" && source.RequestKind == "membership_application" && source.RequestState == "approved":
			// Joining via an approved application also publishes a membership entry fact.
			content.Outcome = "accepted"
		}
		content.Withheld, content.WithheldRoles = withheldCopy(fact.Withheld, source.ResourceType == "organization")
		refs := map[string][]uuid.UUID{"actors": {fact.Attribution.Effective, target}, source.ResourceType + "s": {resource}}
		if fact.Request != nil {
			refs["requests"] = []uuid.UUID{*fact.Request}
		}
		title, body := "Membership update", scope.DisplayName
		switch email {
		case "space_joined":
			title, body = "Welcome to "+scope.DisplayName, "You are now a member of "+scope.DisplayName
		case "space_application_declined":
			title, body = "Application declined", "Your application was declined"
		case "associate_application_decided":
			title = "Your application to " + scope.DisplayName + " was " + outcome
			body = "Your application to associate with " + scope.DisplayName + " was " + outcome
		case "associate_invitation_decided":
			title = recipient.DisplayName + " " + outcome + " the invitation to associate"
			body = recipient.DisplayName + " " + outcome + " an invitation to associate with your organisation"
		case "user_invitation_decided", "organization_invitation_decided":
			title = "Invitation " + outcome
			body = recipient.DisplayName + " " + outcome + " the invitation to join " + scope.DisplayName
		case "vc_invitation_declined":
			title, body = "Invitation declined", "A virtual contributor invitation was declined in "+scope.DisplayName
		}
		return renderLiveNotice(origin, liveNotice{title, body, path, email}, content, refs), nil
	}
}
