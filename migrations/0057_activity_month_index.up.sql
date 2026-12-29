-- A feed over several spaces reads its first two time windows, each one UTC month, and the page rows from one index led
-- by the month (#448): the month's rows of all its spaces lie together, so a window or a page costs about one probe, not
-- one for each space. A space alone keeps reading its own keys from the scope indexes.
CREATE INDEX idx_activity_month ON public.activity((date_trunc('month',created_at AT TIME ZONE 'UTC')), scope_id, created_at DESC, row_id DESC)
  INCLUDE (type, actor_id, subject_id) WHERE visibility;
