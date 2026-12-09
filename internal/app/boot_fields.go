package app

import "context"

const MaxSubspaces = 200

type BootFields struct {
	AccountCreate    bool
	ActorPublic      bool
	ActorPublicPaths []AuthorizationReadPath `json:"-"`
	PostSelections   []PostSelection         `json:"-"`
	SubspacePaths    [][]BootSpaceStep
	Public           bool
	Host             bool
	Leads            bool `json:"leads"`
	CuratedDepth     int  `json:"curatedDepth"`
	Tags             bool `json:"tags"`
	TotalCount       bool
	VideoCall        bool `json:"videoCall"`
	Settings         bool `json:"settings"`
	MemberCount      bool `json:"memberCount"`
	ActivityScore    bool `json:"activityScore"`
	Membership       bool `json:"membership"`
	Actor            bool `json:"actor"`
	Entitlements     bool
	PlanAssignments  bool
	HeaderOnly       bool `json:"-"`
}
type bootFieldsKey struct{}

func WithBootFields(ctx context.Context, fields BootFields) context.Context {
	return context.WithValue(ctx, bootFieldsKey{}, fields)
}
func BootFieldsFrom(ctx context.Context) BootFields {
	fields, _ := ctx.Value(bootFieldsKey{}).(BootFields)
	return fields
}

type BootSpaceStep struct {
	Parent bool
	First  int
}
