-- Source census only. No names, email addresses, payload values or source IDs exported.
SELECT jsonb_build_object(
 'response_policies',(SELECT jsonb_agg(x) FROM (
   SELECT settings#>'{contribution,allowedTypes}' AS allowed_types,
     settings#>'{contribution,enabled}' AS enabled,count(*) AS rows
   FROM legacy.callout GROUP BY 1,2 ORDER BY 1,2) x),
 'contribution_slots',(SELECT jsonb_agg(x) FROM (
   SELECT c.type,num_nonnulls(c."postId",c."whiteboardId",c."memoId",c."linkId",c."collaboraDocumentId") AS body_slots,
     count(*) AS rows,count(*) FILTER(WHERE p.id IS NULL) AS missing_parent
   FROM legacy.callout_contribution c LEFT JOIN legacy.callout p ON p.id=c."calloutId" GROUP BY 1,2) x),
 'document_bodies',jsonb_build_object(
   'whiteboard',(SELECT count(*) FROM legacy.whiteboard),'memo',(SELECT count(*) FROM legacy.memo),
   'default_whiteboard_nonempty',(SELECT count(*) FROM legacy.callout_contribution_defaults WHERE coalesce("whiteboardContent",'')<>'')),
 'files',(SELECT jsonb_build_object('rows',count(*),'declared_bytes',sum(size),
   'missing_external_id',count(*) FILTER(WHERE coalesce("externalID",'')='')) FROM legacy.file),
 'rooms',(SELECT jsonb_agg(x) FROM (SELECT type,count(*) AS rows,
   count(*) FILTER(WHERE "vcData" ? 'matrixRoomId') AS embedded_matrix_ids FROM legacy.room GROUP BY type) x),
 'credential_types',(SELECT jsonb_agg(x) FROM (SELECT type,count(*) AS rows FROM legacy.credential GROUP BY type ORDER BY type) x),
 'notification_shapes',(SELECT jsonb_agg(x) FROM (
   SELECT type,state,category,jsonb_typeof(payload) AS shape,
   ARRAY(SELECT k FROM jsonb_object_keys(CASE WHEN jsonb_typeof(payload)='object' THEN payload ELSE '{}'::jsonb END) k ORDER BY k) AS payload_keys,
   count(*) AS rows,count(*) FILTER(WHERE "receiverID" IS NULL) AS missing_recipient,
   count(*) FILTER(WHERE "triggeredAt" IS NULL) AS missing_event_time
   FROM legacy.in_app_notification GROUP BY 1,2,3,4,5 ORDER BY 1,2,3,4,5) x),
 'activity_shapes',(SELECT jsonb_agg(x) FROM (
   SELECT a.type,count(*) AS rows,
   count(*) FILTER(WHERE u.id IS NULL) AS missing_actor,
   count(*) FILTER(WHERE s.id IS NULL) AS missing_space_scope,
   count(*) FILTER(WHERE coalesce(a.description,'')<>'') AS nonempty_description
   FROM legacy.activity a LEFT JOIN legacy.actor u ON u.id=a."triggeredBy"
   LEFT JOIN legacy.space s ON s."collaborationId"=a."collaborationID" GROUP BY a.type ORDER BY a.type) x),
 'root_handle_collision_groups',(SELECT count(*) FROM (
   SELECT a."nameID" FROM legacy.actor a LEFT JOIN legacy.space s ON s.id=a.id
   WHERE a.type IN ('user','organization','virtual_contributor') OR (a.type='space' AND s."parentSpaceId" IS NULL)
   GROUP BY a."nameID" HAVING count(*)>1) x),
 'target_entities',(SELECT jsonb_object_agg(entity_type,n) FROM (SELECT entity_type,count(*) n FROM entity GROUP BY entity_type) x)
);
