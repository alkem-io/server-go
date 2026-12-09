WITH catalogues AS (
 SELECT p.id,'innovation_pack' type,"accountId" parent_id,"nameID" handle,"profileId" profile_id,
        "createdDate" created_at,"updatedDate" updated_at,"listedInStore" listed,"searchVisibility" visibility,
        (to_jsonb(p)->>'promote')::boolean promote,NULL::text subdomain,NULL::text mode,NULL::text status_filter,
        row_number() OVER (PARTITION BY "nameID" ORDER BY id)>1 duplicate_handle,
        count(*) OVER (PARTITION BY "nameID")>1 pack_collision
 FROM admitted.innovation_pack p
 UNION ALL
 SELECT id,'innovation_hub',"accountId","nameID","profileId","createdDate","updatedDate","listedInStore","searchVisibility",
        NULL,subdomain,lower(type),"spaceVisibilityFilter",
        row_number() OVER (PARTITION BY "nameID" ORDER BY "createdDate",id)>1,false
 FROM admitted.innovation_hub
)
SELECT jsonb_build_object(
 'catalogues',coalesce(jsonb_agg(to_jsonb(catalogues) ORDER BY id),'[]'),
 'pack_handles',(SELECT coalesce(jsonb_agg(DISTINCT "nameID"),'[]') FROM innovation_pack)
) FROM catalogues
