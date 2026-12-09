-- rule: innovation_flow_state-flow-missing
-- class: orphaned
-- why: a state belongs to its flow (ManyToOne innovationFlow); a state with no admitted flow (NULL or an orphaned flow) has no parent
-- cite: S:domain/collaboration/innovation-flow-state/innovation.flow.state.entity.ts:34
SELECT s.id FROM innovation_flow_state s
WHERE NOT EXISTS (SELECT 1 FROM admitted.innovation_flow f WHERE f.id = s."innovationFlowId")

-- rule: innovation_flow_state-comma-name
-- class: bug-heritage
-- why: every legacy path that persists a state name (create, rebuild, add, rename, template apply) refuses a name containing a comma
-- cite: S:domain/collaboration/innovation-flow/innovation.flow.service.ts:868
SELECT s.id FROM innovation_flow_state s WHERE strpos(s."displayName", ',') > 0
