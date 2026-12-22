-- A Matrix client's event may carry content keys Core does not read: Element's bundled URL previews
-- (m.url_previews, MSC4095) on every message with a link, voice-note markers (MSC3245, MSC1767 audio) on audio,
-- MSC1767 file blocks from Element Classic iOS, image info such as is_animated, a custom emoji's shortcode on a
-- reaction. Synapse keeps event content as sent; Core keeps those keys under extra and serves them back, so other
-- clients receive them. A media caption keeps its HTML form, as a text message does (Element X sends formatted
-- captions).
UPDATE public.attribute_type SET value_schema=jsonb_set(value_schema,'{properties,extra}','{"type":"object"}')
WHERE namespace='native' AND kind='message' AND name IN ('text','media','replace','reaction');
UPDATE public.attribute_type
SET value_schema=jsonb_set(value_schema,'{properties}',value_schema->'properties'||'{"format":{"enum":["plain","html"]},"formatted_body":{"type":"string"}}')
WHERE namespace='native' AND kind='message' AND name='media';
-- Element sends /me as m.emote and bots send m.notice: a text message keeps that type, m.text being none.
UPDATE public.attribute_type SET value_schema=jsonb_set(value_schema,'{properties,text_type}','{"enum":["emote","notice"]}')
WHERE namespace='native' AND kind='message' AND name IN ('text','replace');
