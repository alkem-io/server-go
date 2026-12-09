SELECT coalesce(jsonb_agg(to_jsonb(items) ORDER BY owner_id,kind,sort_order),'[]') FROM (
 SELECT h.id owner_id, f.kind, CASE WHEN pg_input_is_valid(ref,'uuid') THEN ref::uuid END target_id, ordinality-1 sort_order
 FROM admitted.innovation_hub h
 CROSS JOIN LATERAL (VALUES ('space', h."spaceListFilter"),
                            ('innovation_pack', h."innovationPackListFilter"),
                            ('virtual_contributor', h."virtualContributorListFilter")) f(kind, refs)
 CROSS JOIN LATERAL unnest(string_to_array(f.refs, ',')) WITH ORDINALITY a(ref, ordinality)
) items
