import pathlib
import tempfile
import unittest
from unittest.mock import patch

import poc_seed


class SeedBoundaryTests(unittest.TestCase):
    def test_only_fixed_loopback_database_is_allowed(self):
        for url in (
            "postgres://x:x@localhost/alkemio",
            "postgres://x:x@production/alkemio_dev_postgres",
            "postgres://x:x@localhost/alkemio_dev_postgres?dbname=alkemio",
            "postgres://x:x@localhost/alkemio_dev_postgres?host=production",
            "postgres://x:x@localhost/alkemio_dev_postgres#fragment",
            "dbname=alkemio_dev_postgres host=localhost",
        ):
            with self.subTest(url=url), self.assertRaises(ValueError):
                poc_seed.validate_url(url)
        for host in ("localhost", "127.0.0.1", "[::1]"):
            url = f"postgres://x:x@{host}:55432/alkemio_dev_postgres"
            self.assertEqual(poc_seed.validate_url(url), url)

    def test_wrong_target_is_rejected_before_source_or_database_access(self):
        with patch.object(poc_seed, "query") as query, self.assertRaises(ValueError):
            poc_seed.seed("postgres://localhost/alkemio", pathlib.Path("missing"), pathlib.Path("missing"))
        query.assert_not_called()

    def test_unrecognized_source_is_unchanged_and_never_reaches_database(self):
        with (tempfile.TemporaryDirectory() as directory, patch.object(poc_seed, "query") as query,
              patch.dict(poc_seed.os.environ, {"POC_SEED_PASSWORD": "test-only-input"})):
            source = pathlib.Path(directory) / "source.dump"
            source.write_bytes(b"not the preserved dump")
            with self.assertRaisesRegex(SystemExit, "not the preserved E1"):
                poc_seed.seed("postgres://localhost/alkemio_dev_postgres", source, pathlib.Path(directory))
            self.assertEqual(source.read_bytes(), b"not the preserved dump")
            query.assert_not_called()

    def test_missing_password_precedes_database_and_kratos_access(self):
        with (patch.dict(poc_seed.os.environ, {}, clear=True),
              patch.object(poc_seed, "query") as query,
              patch.object(poc_seed, "kratos_request") as kratos,
              self.assertRaisesRegex(SystemExit, "POC_SEED_PASSWORD")):
            poc_seed.seed("postgres://localhost/alkemio_dev_postgres", pathlib.Path("missing"), pathlib.Path("missing"))
        query.assert_not_called()
        kratos.assert_not_called()

    def test_identity_credentials_are_supplied_and_ids_come_from_kratos(self):
        user_id = "11111111-1111-4111-8111-111111111111"
        kratos_id = "22222222-2222-4222-8222-222222222222"
        users = [{"id": user_id, "email": "seed@example.test", "firstName": "Seed", "lastName": "User"}]
        identities = []
        with patch.object(poc_seed, "kratos_request", side_effect=[[], {"id": kratos_id}]) as request:
            poc_seed.create_identities("http://localhost:4434", users, "test-only-input", identities)
        self.assertEqual(identities, [(user_id, kratos_id)])
        payload = request.call_args.args[3]
        self.assertEqual(payload["traits"]["email"], users[0]["email"])
        self.assertEqual(payload["credentials"]["password"]["config"]["password"], "test-only-input")
        self.assertNotIn("id", payload)

    def test_existing_kratos_identities_are_never_replaced(self):
        with (patch.object(poc_seed, "kratos_request", return_value=[{"id": "existing"}]) as request,
              self.assertRaisesRegex(SystemExit, "clean Kratos")):
            poc_seed.create_identities("http://localhost:4434", [], "test-only-input", [])
        self.assertEqual(request.call_count, 1)

    def test_database_failure_only_retires_identities_after_proven_rollback(self):
        for linked in ("0", "1", None):
            with self.subTest(linked=linked), tempfile.TemporaryDirectory() as directory:
                source = pathlib.Path(directory) / "source.dump"
                source.write_bytes(b"fixture")
                identities = [("11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222")]
                readbacks = ["", "", linked if linked is not None else SystemExit("connection lost")]
                with (patch.dict(poc_seed.os.environ, {"POC_SEED_PASSWORD": "test-only-input"}),
                      patch.object(poc_seed, "DUMP_SHA256", poc_seed.hashlib.sha256(b"fixture").hexdigest()),
                      patch.object(poc_seed.run, "prepare", return_value=[]),
                      patch.object(poc_seed.run, "sql", side_effect=['["entity"]', '{"entity":3}', '[]']),
                      patch.object(poc_seed, "query", side_effect=readbacks),
                      patch.object(poc_seed, "create_identities", side_effect=lambda a,b,c,d: d.extend(identities)),
                      patch.object(poc_seed, "load", side_effect=RuntimeError("database failure")),
                      patch.object(poc_seed, "retire_identities") as retire,
                      self.assertRaises((RuntimeError, SystemExit))):
                    poc_seed.seed("postgres://localhost/alkemio_dev_postgres", source, pathlib.Path(directory))
                if linked == "0":
                    retire.assert_called_once_with("http://localhost:4434", identities)
                else:
                    retire.assert_not_called()


if __name__ == "__main__":
    unittest.main()
