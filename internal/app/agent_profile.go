package app

import (
	"context"
	"slices"
)

// The point face has already applied the field declarations. The extra read names only this VC.
func (s *BootService) readContributorProfile(ctx context.Context, point *NodeHeader, selected []string) error {
	wants := func(field string) bool {
		return slices.Contains(selected, field) && point.CanReadField(field)
	}
	engine, description, card := wants("engine"), wants("knowledgeDescription"), wants("modelCard")
	if !engine && !description && !card {
		return nil
	}
	profile, err := s.Repository.ReadAgentProfile(ctx, point.ID, engine, description, card)
	if err != nil {
		return err
	}
	target := point.agentProjection()
	target.Engine, target.KnowledgeDescription, target.ModelCard = profile.Engine, profile.KnowledgeDescription, profile.ModelCard
	return nil
}

func (n *NodeHeader) agentProjection() *PublicAgent {
	if n.Details.PublicActor == nil {
		n.Details.PublicActor = &PublicActor{}
	}
	if n.Details.PublicActor.Agent == nil {
		n.Details.PublicActor.Agent = &PublicAgent{}
	}
	return n.Details.PublicActor.Agent
}
