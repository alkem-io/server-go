-- #309: repair the fixed response kind so boards can be copied and receive tasks.
-- The live-post policy guard normally makes the kind immutable. Suspend just that existing guard for its repair.
ALTER TABLE public.post DISABLE TRIGGER post_document_policy;
WITH repaired AS (
 UPDATE public.post SET response_kind='task',updated_at=now()
 WHERE content_kind='task_board' AND response_kind='text'
 RETURNING id
)
UPDATE public.entity e SET updated_at=now() FROM repaired r WHERE e.id=r.id;
ALTER TABLE public.post ENABLE TRIGGER post_document_policy;

-- Map existing text cards to the same task kind as new cards, preserving their IDs, content and column choices.
WITH repaired AS (
 UPDATE public.post card SET content_kind='task',updated_at=now()
 FROM public.entity e JOIN public.post board ON board.id=e.parent_id
 WHERE card.id=e.id AND card.content_kind='text' AND board.content_kind='task_board'
 RETURNING card.id
)
UPDATE public.entity e SET updated_at=now() FROM repaired r WHERE e.id=r.id;
