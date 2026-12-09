package spine_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/cmd/importer/spine"
)

func handleID(n byte) uuid.UUID { return uuid.UUID{0: 0xff, 15: n} }
func ptr[T any](v T) *T         { return &v }
func handleIntent(n byte, input string) spine.PreparedHandleIntent {
	id := handleID(n)
	return spine.PreparedHandleIntent{EntityID: id, EntityType: "space", Scope: ptr(handleID(200)), MintInput: ptr(input), Kind: "fixture",
		Source: struct {
			Table string
			Key   *uuid.UUID
		}{Table: "actor", Key: &id}}
}
func requestFor(intent spine.PreparedHandleIntent, attempt int32) spine.CandidateRequest {
	return spine.CandidateRequest{EntityType: intent.EntityType, Scope: *intent.Scope, MintInput: *intent.MintInput, Attempt: attempt}
}
func nativeAnswers(intent spine.PreparedHandleIntent, words ...string) spine.CandidateSet {
	set := make(spine.CandidateSet, len(words))
	for attempt, word := range words {
		set[requestFor(intent, int32(attempt))] = spine.HandleCandidate{Handle: word, Allowed: true}
	}
	return set
}
func answersFor(intents []spine.PreparedHandleIntent, words ...string) spine.CandidateSet {
	set := make(spine.CandidateSet)
	for _, intent := range intents {
		for key, value := range nativeAnswers(intent, words...) {
			set[key] = value
		}
	}
	return set
}
func propose(t *testing.T, intents []spine.PreparedHandleIntent, answers spine.CandidateSet, holdings spine.HandleHoldings) *spine.HandleProposal {
	t.Helper()
	plan, missing, err := spine.ProposeHandles(intents, answers, holdings)
	require.NoError(t, err)
	require.Empty(t, missing)
	require.NotNil(t, plan)
	return plan
}

func TestProposeHandlesLowestUUIDForEverySourceFamily(t *testing.T) {
	for _, family := range []spine.LegacyFamily{"user", "organization", "virtual_contributor", "space_l0", "space_l1", "space_l2",
		"callout", "response_post", "innovation_pack", "homepage", "template", "template_body", "whiteboard_contribution"} {
		t.Run(string(family), func(t *testing.T) {
			low, high := handleIntent(1, "fixture-word"), handleIntent(2, "fixture-word")
			low.Kind, high.Kind = family, family
			intents := []spine.PreparedHandleIntent{high, low}
			plan := propose(t, intents, answersFor(intents, "fixture-word", "fixture-next"), spine.HandleHoldings{})
			require.Equal(t, low, plan.Handles[0].Intent)
			require.Equal(t, "fixture-word", plan.Handles[0].Handle)
			require.Equal(t, "fixture-next", plan.Handles[1].Handle)
			require.Equal(t, high, intents[0], "source facts and caller order survive")
		})
	}
	a, b := handleIntent(1, "same"), handleIntent(2, "same")
	a.EntityID, b.EntityID = uuid.UUID{0: 1, 15: 255}, uuid.UUID{0: 2, 15: 0}
	plan := propose(t, []spine.PreparedHandleIntent{b, a}, answersFor([]spine.PreparedHandleIntent{a, b}, "base", "suffix"), spine.HandleHoldings{})
	require.Equal(t, a.EntityID, plan.Handles[0].Intent.EntityID, "whole UUID bytes decide, not the trailing byte")
	require.Equal(t, "base", plan.Handles[0].Handle)
}

func TestProposeHandlesCoarseTypeAndActualParent(t *testing.T) {
	a, b, c := handleIntent(1, "same"), handleIntent(2, "same"), handleIntent(3, "same")
	a.Kind, b.Kind, c.Kind = "space_l0", "innovation_pack", "homepage"
	intents := []spine.PreparedHandleIntent{c, b, a}
	plan := propose(t, intents, answersFor(intents, "base", "one", "two"), spine.HandleHoldings{})
	require.Equal(t, []string{"base", "one", "two"}, []string{plan.Handles[0].Handle, plan.Handles[1].Handle, plan.Handles[2].Handle})
	a.EntityType, b.EntityType, c.EntityType = "post", "post", "post"
	a.Kind, b.Kind, c.Kind = "callout", "calendar_event", "callout"
	intents = []spine.PreparedHandleIntent{c, b, a}
	plan = propose(t, intents, answersFor(intents, "base", "one", "two"), spine.HandleHoldings{})
	require.Equal(t, []string{"base", "one", "two"}, []string{plan.Handles[0].Handle, plan.Handles[1].Handle, plan.Handles[2].Handle})
	b.EntityType = "user"
	c.Scope = ptr(handleID(201))
	intents = []spine.PreparedHandleIntent{c, b, a}
	plan = propose(t, intents, answersFor(intents, "base"), spine.HandleHoldings{})
	for _, assignment := range plan.Handles {
		require.Equal(t, "base", assignment.Handle, "different actual parent or coarse type has a separate pool")
	}
}

func TestProposeHandlesVCGlobalKeyKeepsActualAccountParents(t *testing.T) {
	a, b := handleIntent(1, "same"), handleIntent(2, "same")
	a.EntityType, b.EntityType = "virtual_contributor", "virtual_contributor"
	b.Scope = ptr(handleID(201))
	intents := []spine.PreparedHandleIntent{b, a}
	answers := spine.CandidateSet{}
	for _, intent := range intents {
		answers[requestFor(intent, 0)] = spine.HandleCandidate{Handle: "base", Allowed: true}
		answers[requestFor(intent, 1)] = spine.HandleCandidate{Handle: "suffix", Allowed: true}
	}
	plan := propose(t, intents, answers, spine.HandleHoldings{})
	require.Equal(t, "base", plan.Handles[0].Handle)
	require.Equal(t, "suffix", plan.Handles[1].Handle)
	require.Equal(t, *b.Scope, *plan.Handles[1].Intent.Scope)
	holdings := spine.HandleHoldings{Handles: map[spine.HandleKey]uuid.UUID{
		{EntityType: "virtual_contributor", Scope: handleID(210), Handle: "base"}: handleID(99),
	}}
	plan = propose(t, []spine.PreparedHandleIntent{b}, answers, holdings)
	require.Equal(t, "suffix", plan.Handles[0].Handle, "VC in another account occupies the global spelling")
	delete(holdings.Handles, spine.HandleKey{EntityType: "virtual_contributor", Scope: handleID(210), Handle: "base"})
	holdings.Handles[spine.HandleKey{EntityType: "user", Scope: *b.Scope, Handle: "base"}] = handleID(99)
	plan = propose(t, []spine.PreparedHandleIntent{b}, answers, holdings)
	require.Equal(t, "base", plan.Handles[0].Handle)
}

func TestProposeHandlesNativeRequestsProtectWholePopulation(t *testing.T) {
	a, b, c := handleIntent(1, "same"), handleIntent(2, "same"), handleIntent(3, "different")
	intents := []spine.PreparedHandleIntent{c, b, a}
	plan, missing, err := spine.ProposeHandles(intents, nil, spine.HandleHoldings{})
	require.NoError(t, err)
	require.Nil(t, plan)
	require.Equal(t, []spine.CandidateRequest{requestFor(a, 0), requestFor(c, 0)}, missing)
	answers := nativeAnswers(a, "word", "word-1", "word-2")
	for key, value := range nativeAnswers(c, "word-1") {
		answers[key] = value
	}
	plan = propose(t, intents, answers, spine.HandleHoldings{})
	require.Equal(t, []string{"word", "word-2", "word-1"}, []string{plan.Handles[0].Handle, plan.Handles[1].Handle, plan.Handles[2].Handle})
	require.Equal(t, plan, propose(t, []spine.PreparedHandleIntent{a, b, c}, answers, spine.HandleHoldings{}))
	delete(answers, requestFor(a, 2))
	plan, missing, err = spine.ProposeHandles(intents, answers, spine.HandleHoldings{})
	require.NoError(t, err)
	require.Nil(t, plan)
	require.Equal(t, []spine.CandidateRequest{requestFor(a, 2)}, missing)
}

func TestProposeHandlesAllowanceAndCanonicalHoldings(t *testing.T) {
	intent := handleIntent(9, "holder")
	answers := nativeAnswers(intent, "reserved", "occupied", "free")
	answers[requestFor(intent, 0)] = spine.HandleCandidate{Handle: "reserved"}
	key := spine.HandleKey{EntityType: intent.EntityType, Scope: *intent.Scope, Handle: "occupied"}
	holdings := spine.HandleHoldings{Handles: map[spine.HandleKey]uuid.UUID{key: handleID(99)}}
	plan := propose(t, []spine.PreparedHandleIntent{intent}, answers, holdings)
	require.Equal(t, "free", plan.Handles[0].Handle)
	holdings.Handles[key] = intent.EntityID
	plan = propose(t, []spine.PreparedHandleIntent{intent}, answers, holdings)
	require.Equal(t, "occupied", plan.Handles[0].Handle, "the canonical incumbent keeps its spelling")
}

func TestProposeHandlesRequiredFacts(t *testing.T) {
	changes := []func(*spine.PreparedHandleIntent){
		func(x *spine.PreparedHandleIntent) { x.Scope = nil }, func(x *spine.PreparedHandleIntent) { x.Scope = ptr(uuid.Nil) },
		func(x *spine.PreparedHandleIntent) { x.EntityType = "" }, func(x *spine.PreparedHandleIntent) { x.MintInput = nil },
		func(x *spine.PreparedHandleIntent) { x.Kind = "" }, func(x *spine.PreparedHandleIntent) {
			x.Source = struct {
				Table string
				Key   *uuid.UUID
			}{}
		},
		func(x *spine.PreparedHandleIntent) { x.EntityID = uuid.Nil },
	}
	for _, change := range changes {
		intent := handleIntent(1, "fixture")
		change(&intent)
		plan, _, err := spine.ProposeHandles([]spine.PreparedHandleIntent{intent}, nil, spine.HandleHoldings{})
		require.ErrorIs(t, err, spine.ErrHandleFactsUnknown)
		require.Nil(t, plan)
	}
	intent := handleIntent(1, "fixture")
	_, _, err := spine.ProposeHandles([]spine.PreparedHandleIntent{intent, intent}, nil, spine.HandleHoldings{})
	require.ErrorIs(t, err, spine.ErrHandleFactsUnknown)
	var malformed spine.PreparedHandleIntent
	require.Error(t, json.Unmarshal([]byte(`{"EntityID":"malformed"}`), &malformed))
	require.Error(t, json.Unmarshal([]byte(`{"Scope":"malformed"}`), &malformed))
	propose(t, []spine.PreparedHandleIntent{intent}, nativeAnswers(intent, "native-derived"), spine.HandleHoldings{})
}
