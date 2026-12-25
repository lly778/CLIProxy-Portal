import importlib.util
import pathlib
import tempfile
import unittest
from unittest import mock

spec = importlib.util.spec_from_file_location("collector", pathlib.Path(__file__).with_name("collect-host-log-metrics.py"))
collector = importlib.util.module_from_spec(spec)
spec.loader.exec_module(collector)


class StorageTests(unittest.TestCase):
    def test_cpr_health_only_accepts_docker_health_states(self):
        with tempfile.TemporaryDirectory() as temp:
            results = [mock.Mock(stdout="running 0 false healthy\n"), mock.Mock(stdout="running 0 false unhealthy\n"), mock.Mock(stdout="unexpected output")]
            with mock.patch.object(collector.subprocess, "run", side_effect=results) as run:
                self.assertEqual(collector.cpr_health(temp), {"app": "healthy", "postgres": "unhealthy"})
                self.assertEqual(run.call_count, 3)
                for call in run.call_args_list:
                    self.assertNotIn(".Config", " ".join(call.args[0]))
            with mock.patch.object(collector.subprocess, "run", side_effect=OSError):
                self.assertEqual(collector.cpr_health(temp), {})
            self.assertEqual(collector.cpr_health(pathlib.Path(temp) / "missing"), {})

    def test_stopped_container_and_sqlite_volume(self):
        for line, expected in (("exited 0 false unhealthy", "stopped"), ("exited 0 false", "stopped"),
                               ("exited 1 false healthy", "unhealthy"), ("exited 137 true", "unhealthy"),
                               ("running 0 false starting", "starting"), ("running 0 false", None)):
            with mock.patch.object(collector.subprocess, "run", return_value=mock.Mock(stdout=line)):
                self.assertEqual(collector.docker_health("test"), expected)
        with tempfile.TemporaryDirectory() as temp:
            db = pathlib.Path(temp) / "usage.sqlite"
            self.assertIsNone(collector.sqlite_size(db))
            db.write_bytes(b"x" * 123)
            self.assertEqual(collector.sqlite_size(db), 123)
            db.with_name("usage.sqlite-wal").write_bytes(b"x" * 2)
            db.with_name("usage.sqlite-shm").write_bytes(b"x" * 3)
            self.assertEqual(collector.sqlite_size(db), 128)

    def test_data_size_includes_native_index_wal_and_logs_without_following_links(self):
        with tempfile.TemporaryDirectory() as temp:
            root = pathlib.Path(temp)
            for name, size in [("agy/conversations/session.db", 100), ("portal-sessions.db", 20), ("portal-sessions.db-wal", 10), ("agy/log/cli.log", 30)]:
                path = root / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(b"x" * size)
            self.assertEqual(collector.directory_size(root), 160)
            # Linux production quota-home contains this back-reference.
            try:
                (root / "linked-agy").symlink_to(root / "agy", target_is_directory=True)
            except OSError:
                pass
            self.assertEqual(collector.directory_size(root), 160)
            self.assertEqual(collector.directory_size(root / "absent"), 0)
            self.assertIsNone(collector.directory_size(root / "portal-sessions.db"))
            with mock.patch.object(collector.os, "scandir", side_effect=PermissionError):
                self.assertIsNone(collector.directory_size(root))

    def test_cpr_storage_separates_volumes_and_logs(self):
        with tempfile.TemporaryDirectory() as temp, mock.patch.object(collector, "docker_log_size", return_value=7):
            root = pathlib.Path(temp)
            for name, size in (("postgres", 20), ("redis", 30), ("logs", 40), ("data", 50)):
                (root / name).mkdir()
                (root / name / "secret").write_bytes(b"x" * size)
            self.assertEqual(collector.cpr_sizes(root), {
                "postgres": 20, "redis": 30, "logs": 40, "data": 50,
                "app_log": 7, "postgres_log": 7, "redis_log": 7,
            })
            self.assertEqual(collector.cpr_sizes(root / "absent"), {})
            self.assertIsNone(collector.cpr_sizes(root / "logs")["postgres"])

    def test_collect_adds_just_metadata_bytes(self):
        with tempfile.TemporaryDirectory() as temp, mock.patch.object(collector, "docker_log_size", return_value=4):
            root = pathlib.Path(temp)
            (root / "main.log").write_bytes(b"log")
            with mock.patch.object(collector, "docker_health", return_value="stopped"):
                data = collector.collect(root, root / "missing-agy", root / "missing-cpr", root / "missing-db")
            self.assertEqual(data["cpamp_health"], "stopped")
            self.assertIsNone(data["cpamp_bytes"])
            self.assertEqual(data["agy_data_bytes"], 0)
            self.assertEqual(data["cpa_main_log_bytes"], 3)
            self.assertEqual(data["container_log_bytes"], {"portal": 4, "cpamp": 4, "cpa": 4})


if __name__ == "__main__":
    unittest.main()
