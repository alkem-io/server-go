-- alkem-io/server-go#237 (the user, 2026-12-15: a limit stays only with a named harm and a measured number). The post lists name their
-- own page maximum in Go (SpacePostsLimit and PostResponsesLimit, the user's 500 per request until release, S23-LIST-PAGE-500) and
-- answer a larger request with a full page and a next page. The post read request domain held a second, shared ceiling of 100 that
-- refused every request above it; it keeps only the sign of the page size.
ALTER DOMAIN public.post_read_request DROP CONSTRAINT post_read_request_check;
ALTER DOMAIN public.post_read_request ADD CONSTRAINT post_read_request_check
CHECK (COALESCE(
  (VALUE).key IS NOT NULL
  AND ((VALUE).id IS NOT NULL OR (VALUE).parent IS NOT NULL)
  AND (VALUE).mine IS NOT NULL
  AND (VALUE).ordering IS NOT NULL
  AND (VALUE).first >= 0
  AND (VALUE).after_id IS NOT NULL
  AND (VALUE).after_sort_order IS NOT NULL
  AND (VALUE).after_created_at IS NOT NULL
  AND (VALUE).after_last_message_at IS NOT NULL
  AND COALESCE(array_ndims((VALUE).kinds),1)=1
  AND COALESCE(array_ndims((VALUE).response_kinds),1)=1
  AND COALESCE(array_ndims((VALUE).tags),1)=1
  AND COALESCE(array_ndims((VALUE).labels),1)=1
  AND array_position((VALUE).kinds,NULL) IS NULL
  AND array_position((VALUE).response_kinds,NULL) IS NULL
  AND (VALUE).tags IS NOT NULL AND array_position((VALUE).tags,NULL) IS NULL
  AND (VALUE).labels IS NOT NULL AND array_position((VALUE).labels,NULL) IS NULL,
  false));
