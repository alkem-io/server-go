import tempfile
import unittest
from pathlib import Path

from check_file_references import go_writers, query_writes


class FileReferenceGate(unittest.TestCase):
    def test_detects_carrier_columns_in_inserts_ctes_and_upserts(self):
        columns = {'post': {'settings'}}
        self.assertTrue(query_writes('INSERT INTO public.post (settings) VALUES ($1)', columns, set()))
        self.assertTrue(query_writes('WITH q AS (UPDATE post SET settings=$1 RETURNING id) SELECT * FROM q', columns, set()))
        self.assertTrue(query_writes('INSERT INTO post (id) VALUES ($1) ON CONFLICT (id) DO UPDATE SET settings=$2', columns, set()))
        self.assertFalse(query_writes('UPDATE post SET updated_at=now()', columns, set()))

    def test_new_caller_and_locator_scan_need_shared_admission(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            source = root / 'internal/adapter/postgres/writer.go'
            source.parent.mkdir(parents=True)
            source.write_text('''package postgres
import (
    "regexp"
    s "strings"
)
func (r writer) Save() { r.db.WriteSettings(ctx, raw) }
func (r writer) Check() { ownTexts(ctx, r, owner, raw); r.q.WriteSettings(ctx, raw) }
func (r writer) CommentOnly() {
    // ownTexts(ctx, r, owner, raw)
    r.db.WriteSettings(ctx, raw)
}
var multiline = regexp.MustCompile(
    `/api/files/[^/]+`,
)
var file = regexp.MustCompile(`/api/files/[^/]+`)
var concatenated = regexp.MustCompile("/api/files/" + "[^/]+")
var id = regexp.MustCompile(`[0-9a-fA-F-]{36}`)
var nested = s.HasPrefix(s.TrimSpace(raw), "/api/files/")
func (r writer) BeforeClosure() { r.db.WriteSettings(ctx, raw) }
var callback = func() { ownTexts(ctx, r, owner, raw) }
''')
            findings, errors = go_writers(root, {'WriteSettings'})
            self.assertEqual({'internal/adapter/postgres/writer.go:Save:WriteSettings',
                              'internal/adapter/postgres/writer.go:CommentOnly:WriteSettings',
                              'internal/adapter/postgres/writer.go:BeforeClosure:WriteSettings'}, findings)
            self.assertEqual(5, sum('file locators must be identified' in error for error in errors))
