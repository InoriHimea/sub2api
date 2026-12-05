"""Focused tests for release_delivery.py: URL building, checksum parsing,
manifest extraction from a real tar, controller identity aggregate,
bundle-tool equality guard, version naming, auth routing, and the production
deploy window (four release pins, terminal-state normalization, disarm on
success and failure, no-requeue reconciliation) driven by an in-memory Bamboo
stub. No test touches the network."""

import io
import json
import tarfile
import tempfile
import unittest
from pathlib import Path

import release_delivery as rd


class NexusUrlTest(unittest.TestCase):
    def test_release_asset_url(self):
        self.assertEqual(
            rd.release_asset_url("v0.2.24", "release-bundle.tar.gz"),
            "https://nexus.mellivora.com.cn:18082/repository/github-group/"
            "InoriHimea/sub2api/releases/download/v0.2.24/release-bundle.tar.gz",
        )

    def test_repo_raw_url(self):
        self.assertEqual(
            rd.repo_raw_url("d9e9965d" + "f" * 32, "scripts/ci/bamboo_cd.py"),
            "https://nexus.mellivora.com.cn:18082/repository/github-group/"
            "InoriHimea/sub2api/raw/d9e9965dffffffffffffffffffffffffffffffff/scripts/ci/bamboo_cd.py",
        )


class ChecksumParsingTest(unittest.TestCase):
    def test_standard_sha256sum_line(self):
        digest = "a" * 64
        self.assertEqual(rd.parse_sha256_file(f"{digest}  release-bundle.tar.gz\n",
                                             "release-bundle.tar.gz"), digest)

    def test_binary_mode_line(self):
        digest = "b" * 64
        self.assertEqual(rd.parse_sha256_file(f"{digest} *release-bundle.tar.gz",
                                             "release-bundle.tar.gz"), digest)

    def test_rejects_missing_entry(self):
        with self.assertRaises(rd.DeliveryError):
            rd.parse_sha256_file("c" * 64 + "  other.txt", "release-bundle.tar.gz")

    def test_rejects_non_digest(self):
        with self.assertRaises(rd.DeliveryError):
            rd.parse_sha256_file("nothex  release-bundle.tar.gz", "release-bundle.tar.gz")


class ControllerIdentityTest(unittest.TestCase):
    def test_identity_matches_bamboo_cd_algorithm(self):
        # Reference implementation copied from bamboo_cd.py controller_identity.
        import hashlib

        def reference(files: dict) -> str:
            return hashlib.sha256(
                json.dumps(files, sort_keys=True, separators=(",", ":")).encode()
            ).hexdigest()

        files = {name: hashlib.sha256(name.encode()).hexdigest() for name in rd.CONTROLLER_FILES}
        self.assertEqual(rd.controller_identity(files), reference(files))

    def test_identity_rejects_wrong_file_set(self):
        files = {name: "x" for name in rd.CONTROLLER_FILES}
        files.pop("deploy.sh")
        with self.assertRaises(rd.DeliveryError):
            rd.controller_identity(files)


class ManifestAndToolsTest(unittest.TestCase):
    def _make_bundle(self, root: Path) -> Path:
        manifest = {"schema": 1, "tag": "v9.9.9", "sha": "c" * 40, "version": "9.9.9",
                    "binary_sha256": "d" * 64, "image_id": "sha256:e" * 1}
        tools = {name: f"content-of-{name}".encode() for name in rd.BUNDLE_TOOL_FILES}
        bundle = root / "release-bundle.tar.gz"
        with tarfile.open(bundle, "w:gz") as archive:
            info = tarfile.TarInfo("release/manifest.json")
            payload = json.dumps(manifest).encode()
            info.size = len(payload)
            archive.addfile(info, io.BytesIO(payload))
            for name, payload_bytes in tools.items():
                info = tarfile.TarInfo(f"release/tools/{name}")
                info.size = len(payload_bytes)
                archive.addfile(info, io.BytesIO(payload_bytes))
        return bundle

    def test_read_bundle_manifest(self):
        with tempfile.TemporaryDirectory() as tmp:
            bundle = self._make_bundle(Path(tmp))
            manifest = rd.read_bundle_manifest(bundle)
            self.assertEqual(manifest["tag"], "v9.9.9")
            self.assertEqual(manifest["sha"], "c" * 40)

    def test_extract_bundle_tools_and_equality(self):
        with tempfile.TemporaryDirectory() as tmp:
            bundle = self._make_bundle(Path(tmp))
            stage = Path(tmp) / "tools"
            rd.extract_bundle_files(bundle, list(rd.BUNDLE_TOOL_FILES), stage)
            for name in rd.BUNDLE_TOOL_FILES:
                self.assertEqual((stage / name).read_text(), f"content-of-{name}")

    def test_extract_rejects_incomplete_tools(self):
        with tempfile.TemporaryDirectory() as tmp:
            bundle = Path(tmp) / "thin.tar.gz"
            with tarfile.open(bundle, "w:gz") as archive:
                info = tarfile.TarInfo("release/tools/deploy.sh")
                payload = b"x"
                info.size = len(payload)
                archive.addfile(info, io.BytesIO(payload))
            with self.assertRaises(rd.DeliveryError):
                rd.extract_bundle_files(bundle, list(rd.BUNDLE_TOOL_FILES), Path(tmp) / "out")


class NamingAndStateTest(unittest.TestCase):
    def test_release_version_name(self):
        self.assertEqual(rd.release_version_name("v0.2.23-2", "d9e9965df618ccb0"), "v0.2.23-2-intake-d9e9965d")

    def test_state_roundtrip(self):
        original = rd.save_state
        try:
            with tempfile.TemporaryDirectory() as tmp:
                rd.DELIVERY_DIR = Path(tmp)
                rd.save_state("v1.2.3", {"tag": "v1.2.3", "commit": "abc"})
                self.assertEqual(rd.load_state("v1.2.3")["tag"], "v1.2.3")
        finally:
            rd.DELIVERY_DIR = original


class AuthRoutingTest(unittest.TestCase):
    """PAT/cookie routing: default PAT file, cookie preference, no-auth and
    token-only refusals for the admin-ajax-bound pins phase."""

    def _args(self, token_file=None, cookie=None):
        import argparse
        return argparse.Namespace(bamboo_token_file=token_file, bamboo_cookie=cookie)

    def test_default_pat_path_used_when_present(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "bamboo.pat"
            path.write_text("tok-123\n")
            original = rd.BAMBOO_PAT_FILE
            rd.BAMBOO_PAT_FILE = path
            try:
                bamboo = rd.bamboo_from_args(self._args())
                self.assertEqual(bamboo.token, "tok-123")
                self.assertIsNone(bamboo.cookie)
            finally:
                rd.BAMBOO_PAT_FILE = original

    def test_cookie_preferred_when_given(self):
        bamboo = rd.bamboo_from_args(self._args(cookie="JSESSIONID=x"))
        self.assertIsNone(bamboo.token)
        self.assertEqual(bamboo.cookie, "JSESSIONID=x")

    def test_explicit_token_file_wins_over_default(self):
        with tempfile.TemporaryDirectory() as tmp:
            explicit = Path(tmp) / "other.pat"
            explicit.write_text("explicit")
            default = Path(tmp) / "default.pat"
            default.write_text("default")
            original = rd.BAMBOO_PAT_FILE
            rd.BAMBOO_PAT_FILE = default
            try:
                bamboo = rd.bamboo_from_args(self._args(token_file=str(explicit)))
                self.assertEqual(bamboo.token, "explicit")
            finally:
                rd.BAMBOO_PAT_FILE = original

    def test_no_auth_blocked(self):
        with tempfile.TemporaryDirectory() as tmp:
            original = rd.BAMBOO_PAT_FILE
            rd.BAMBOO_PAT_FILE = Path(tmp) / "absent.pat"
            try:
                with self.assertRaises(rd.DeliveryError):
                    rd.bamboo_from_args(self._args())
            finally:
                rd.BAMBOO_PAT_FILE = original

    def test_empty_default_pat_blocked(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "bamboo.pat"
            path.write_text("   \n")
            original = rd.BAMBOO_PAT_FILE
            rd.BAMBOO_PAT_FILE = path
            try:
                with self.assertRaises(rd.DeliveryError):
                    rd.bamboo_from_args(self._args())
            finally:
                rd.BAMBOO_PAT_FILE = original

    def test_pins_guard_accepts_cookie_session(self):
        rd.require_cookie_session(rd.Bamboo("https://x", cookie="JSESSIONID=x"))

    def test_pins_guard_refuses_token_only_session(self):
        with self.assertRaises(rd.DeliveryError) as caught:
            rd.require_cookie_session(rd.Bamboo("https://x", token="t"))
        self.assertIn("--bamboo-cookie", str(caught.exception))

    def test_pins_guard_refuses_missing_auth(self):
        with self.assertRaises(rd.DeliveryError):
            rd.require_cookie_session(rd.Bamboo("https://x"))


class LifecycleNormalizationTest(unittest.TestCase):
    def test_build_and_deployment_letter_cases(self):
        self.assertEqual(rd.normalize_lifecycle("Finished"), "FINISHED")
        self.assertEqual(rd.normalize_lifecycle("FINISHED"), "FINISHED")
        self.assertEqual(rd.normalize_lifecycle(None), "")

    def test_terminal_states(self):
        for value in ("Finished", "FINISHED", "CANCELLED", "NOT_BUILT"):
            self.assertTrue(rd.is_terminal_lifecycle(value), value)
        for value in ("Queued", "In Progress", "IN_PROGRESS", None, ""):
            self.assertFalse(rd.is_terminal_lifecycle(value), value)

    def test_only_finished_success_counts(self):
        self.assertTrue(rd.deployment_succeeded(
            {"lifeCycleState": "FINISHED", "deploymentState": "SUCCESS"}))
        self.assertFalse(rd.deployment_succeeded(
            {"lifeCycleState": "FINISHED", "deploymentState": "FAILED"}))
        self.assertFalse(rd.deployment_succeeded(
            {"lifeCycleState": "QUEUED", "deploymentState": "SUCCESS"}))


class ProductionReleasePinsTest(unittest.TestCase):
    STATE = {"tag": "v0.2.27", "commit": "1cc989f97" + "0" * 31,
             "archive_sha256": "a" * 64, "controller_sha256": "b" * 64}

    def test_four_independent_pins(self):
        pins = rd.production_release_pins(self.STATE)
        self.assertEqual(set(pins), set(rd.PRODUCTION_RELEASE_PINS))
        self.assertEqual(pins["approved_release_tag"], "v0.2.27")
        self.assertEqual(pins["approved_release_commit"], self.STATE["commit"])
        self.assertEqual(pins["approved_archive_sha256"], "a" * 64)
        self.assertEqual(pins["approved_controller_sha256"], "b" * 64)

    def test_missing_material_blocks(self):
        state = dict(self.STATE)
        state.pop("controller_sha256")
        with self.assertRaises(rd.DeliveryError) as caught:
            rd.production_release_pins(state)
        self.assertIn("approved_controller_sha256", str(caught.exception))


class FakeBamboo:
    """In-memory Bamboo REST stub: variable store with write/readback, one-shot
    deployment queue, scripted result polls. Records every call so tests can
    assert ordering, write counts and that nothing was requeued."""

    def __init__(self, variables=None, approval="APPROVED", result_pages=None,
                 build_pages=None, queue_response=None, latest_build=7,
                 readback_overrides=None, on_result_poll=None, environment_results=None,
                 plan_variables=None, plan_rest=True, plan_readback_overrides=None,
                 plan_duplicate=None, cookie=None, token="pat-token"):
        self.variables = dict(variables or {})
        self.cookie = cookie
        self.token = token
        self.plan_variables = dict(plan_variables if plan_variables is not None else {
            "release_tag": "v0.0.0", "release_commit": "0" * 40,
            "release_archive_sha256": "0" * 64,
            "release_archive_path": "/old/release-bundle.tar.gz",
            "controller_sha256": "0" * 64})
        self.plan_rest = plan_rest
        self.plan_readback_overrides = dict(plan_readback_overrides or {})
        self.plan_duplicate = plan_duplicate
        self.plan_write_log = []
        self.approval = approval
        self.result_pages = list(result_pages or [])
        self.build_pages = list(build_pages or [])
        self.queue_response = {"deploymentResultId": 42237999} if queue_response is None else queue_response
        self.latest_build = latest_build
        self.readback_overrides = dict(readback_overrides or {})
        self.on_result_poll = on_result_poll
        self.environment_results = environment_results or []
        self.calls = []
        self.write_log = []
        self.queue_posts = 0
        self.intake_posts = 0

    def request(self, method, path, *, form=None, json_body=None, expect=(200, 201)):
        self.calls.append((method, path, json_body))
        env = f"/rest/api/latest/deploy/environment/{rd.PRODUCTION_ENV_ID}"
        if method == "POST" and path == env + "/variable":
            name, value = json_body["name"], json_body["value"]
            self.write_log.append((name, value, dict(self.variables)))
            if name in self.variables:
                return 400, '{"message":"duplicate variable"}'
            self.variables[name] = value
            return 201, json.dumps({"name": name, "value": value})
        if method == "DELETE" and path.startswith(env + "/variable/"):
            self.variables.pop(path.rsplit("/", 1)[1], None)
            return 204, ""
        if method == "GET" and path.startswith(env + "/variable/"):
            name = path.rsplit("/", 1)[1]
            if name in self.readback_overrides:
                return 200, json.dumps({"name": name, "value": self.readback_overrides[name]})
            if name not in self.variables:
                return 404, '{"message":"not found"}'
            return 200, json.dumps({"name": name, "value": self.variables[name]})
        if method == "GET" and path.startswith(env + "/results"):
            return 200, json.dumps({"results": self.environment_results})
        if method == "GET" and path.startswith("/rest/api/latest/deploy/version/"):
            return 200, json.dumps({"versionGeneralState": self.approval})
        if method == "POST" and path.startswith("/rest/api/latest/queue/deployment"):
            self.queue_posts += 1
            return 200, json.dumps(self.queue_response)
        if method == "GET" and path.startswith("/rest/api/latest/deploy/result/"):
            if self.on_result_poll:
                self.on_result_poll()
            page = self.result_pages.pop(0) if self.result_pages else {
                "lifeCycleState": "FINISHED", "deploymentState": "SUCCESS"}
            return 200, json.dumps(page)
        if method == "POST" and path.startswith(f"/rest/api/latest/queue/{rd.PLAN_KEY}"):
            self.intake_posts += 1
            number = self.latest_build + 1
            return 200, json.dumps({"buildNumber": number,
                                    "buildResultKey": f"{rd.PLAN_KEY}-{number}"})
        if method == "GET" and path.startswith(f"/rest/api/latest/result/{rd.PLAN_KEY}?"):
            return 200, json.dumps({"results": {"result": [{"buildNumber": self.latest_build}]}})
        if method == "GET" and path.startswith(f"/rest/api/latest/result/{rd.PLAN_KEY}-"):
            page = self.build_pages.pop(0) if self.build_pages else {
                "lifeCycleState": "Finished", "buildState": "Successful"}
            return 200, json.dumps(page)
        plan_base = f"/rest/api/latest/plan/{rd.PLAN_KEY}/variables"
        if path == plan_base or path.startswith(plan_base + "/"):
            if not self.plan_rest:
                return 404, '{"message":"not found"}'
            name = path[len(plan_base) + 1:] if path.startswith(plan_base + "/") else None
            if method == "GET" and name is None:
                items = [{"name": k, "value": v} for k, v in self.plan_variables.items()]
                if self.plan_duplicate:
                    items.append({"name": self.plan_duplicate,
                                  "value": self.plan_variables.get(self.plan_duplicate, "x")})
                return 200, json.dumps(items)
            if method == "GET":
                if name in self.plan_readback_overrides:
                    return 200, json.dumps({"name": name, "value": self.plan_readback_overrides[name]})
                if name not in self.plan_variables:
                    return 404, '{"message":"not found"}'
                return 200, json.dumps({"name": name, "value": self.plan_variables[name]})
            if method == "PUT":
                if name not in self.plan_variables:
                    return 404, '{"message":"not found"}'
                self.plan_variables[name] = json_body["value"]
                self.plan_write_log.append(("PUT", name, json_body["value"]))
                return 200, json.dumps({"name": name, "value": json_body["value"]})
            if method == "POST":
                key = json_body["name"]
                if key in self.plan_variables:
                    return 400, '{"message":"duplicate variable"}'
                self.plan_variables[key] = json_body["value"]
                self.plan_write_log.append(("POST", key, json_body["value"]))
                return 201, json.dumps({"name": key, "value": json_body["value"]})
        raise AssertionError(f"unexpected Bamboo call {method} {path}")

    def variable_writes(self):
        return [name for name, _, _ in self.write_log]


class DeployWindowTest(unittest.TestCase):
    """Production window contract: four pins written and read back while the
    selectors are UNAPPROVED, one queue POST, exact result polling, terminal
    disarm on success AND failure, and reconciliation without requeueing."""

    def setUp(self):
        import argparse
        self._argparse = argparse
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self._saved = (rd.DELIVERY_DIR, rd.POLL_SECONDS, rd.POLL_ATTEMPTS, rd.bamboo_from_args)
        rd.DELIVERY_DIR = Path(tmp.name)
        rd.POLL_SECONDS, rd.POLL_ATTEMPTS = 0, 3
        self.addCleanup(self._restore)
        self.state = {"tag": "v0.2.27", "commit": "1cc989f97" + "0" * 31,
                      "archive_sha256": "a" * 64, "controller_sha256": "b" * 64,
                      "version_id": 5001, "version_name": "v0.2.27-intake-1cc989f9"}
        rd.save_state("v0.2.27", self.state)

    def _restore(self):
        (rd.DELIVERY_DIR, rd.POLL_SECONDS, rd.POLL_ATTEMPTS, rd.bamboo_from_args) = self._saved

    def _args(self, target="gateway3", result_id=None):
        return self._argparse.Namespace(tag="v0.2.27", target=target, result_id=result_id,
                                        bamboo_token_file=None, bamboo_cookie="JSESSIONID=x")

    def _run(self, fake, command="deploy", target="gateway3", result_id=None):
        rd.bamboo_from_args = lambda args: fake
        args = self._args(target, result_id)
        return rd.cmd_deploy(args) if command == "deploy" else rd.cmd_reconcile(args)

    def _disarmed(self):
        return {name: rd.UNAPPROVED for name in rd.TARGET_SELECTORS}

    def test_pins_written_before_arming_then_success_disarms(self):
        fake = FakeBamboo(variables=self._disarmed(), result_pages=[
            {"lifeCycleState": "QUEUED", "deploymentState": "UNKNOWN"},
            {"lifeCycleState": "FINISHED", "deploymentState": "SUCCESS"},
        ])
        state = self._run(fake)
        self.assertEqual(fake.queue_posts, 1)
        self.assertEqual(fake.variable_writes()[:4], list(rd.PRODUCTION_RELEASE_PINS))
        # existing variables are deleted and recreated, so a name can be logged
        # twice; first-occurrence order is the contract order
        order = list(dict.fromkeys(fake.variable_writes()))
        self.assertEqual(order[:4], list(rd.PRODUCTION_RELEASE_PINS))
        self.assertEqual(order[4:6], list(rd.TARGET_SELECTORS))
        # selectors were still UNAPPROVED while each release pin was written
        for name, _, snapshot in fake.write_log[:4]:
            for selector in rd.TARGET_SELECTORS:
                self.assertEqual(snapshot.get(selector), rd.UNAPPROVED, name)
        for name, value in rd.production_release_pins(self.state).items():
            self.assertEqual(fake.variables[name], value)
        self.assertEqual(fake.variables["approved_target"], rd.UNAPPROVED)
        self.assertEqual(fake.variables["approved_target_key_path"], rd.UNAPPROVED)
        self.assertTrue(state["pending_deployment"]["terminal"])
        self.assertEqual(state["pending_deployment"]["outcome"], "SUCCESS")
        self.assertEqual(state["deployments"]["gateway3"], 42237999)

    def test_result_id_persisted_before_first_poll(self):
        seen = {}
        fake = FakeBamboo(variables=self._disarmed(),
                          on_result_poll=lambda: seen.update(rd.load_state("v0.2.27")))
        self._run(fake)
        self.assertEqual(seen["pending_deployment"]["result_id"], 42237999)
        self.assertFalse(seen["pending_deployment"]["terminal"])

    def test_failed_deployment_disarms_and_raises(self):
        fake = FakeBamboo(variables=self._disarmed(), result_pages=[
            {"lifeCycleState": "FINISHED", "deploymentState": "FAILED"}])
        with self.assertRaises(rd.DeliveryError):
            self._run(fake)
        self.assertEqual(fake.queue_posts, 1)
        self.assertEqual(fake.variables["approved_target"], rd.UNAPPROVED)
        self.assertEqual(fake.variables["approved_target_key_path"], rd.UNAPPROVED)
        state = rd.load_state("v0.2.27")
        self.assertTrue(state["pending_deployment"]["terminal"])
        self.assertEqual(state["pending_deployment"]["outcome"], "FAILED")

    def test_pin_readback_mismatch_blocks_before_queue(self):
        fake = FakeBamboo(variables=self._disarmed(),
                          readback_overrides={"approved_archive_sha256": "f" * 64})
        with self.assertRaises(rd.DeliveryError) as caught:
            self._run(fake)
        self.assertIn("approved_archive_sha256", str(caught.exception))
        self.assertIn("verification failed", str(caught.exception))
        self.assertEqual(fake.queue_posts, 0)
        self.assertNotIn("approved_target", fake.variable_writes())

    def test_armed_selector_refuses_new_window(self):
        fake = FakeBamboo(variables={"approved_target": "sub2api3",
                                     "approved_target_key_path": "/data/sub2api-cd/keys/sub2api3-deploy.ed25519"})
        with self.assertRaises(rd.DeliveryError) as caught:
            self._run(fake)
        self.assertIn("already armed", str(caught.exception))
        self.assertEqual(fake.queue_posts, 0)
        self.assertEqual(fake.write_log, [])

    def test_unapproved_release_blocks(self):
        fake = FakeBamboo(variables=self._disarmed(), approval="NOT_APPROVED")
        with self.assertRaises(rd.DeliveryError):
            self._run(fake)
        self.assertEqual(fake.queue_posts, 0)
        self.assertEqual(fake.write_log, [])

    def test_version_name_must_bind_verified_material(self):
        state = rd.load_state("v0.2.27")
        state["version_name"] = "v0.2.24-intake-67bf4862"
        rd.save_state("v0.2.27", state)
        fake = FakeBamboo(variables=self._disarmed())
        with self.assertRaises(rd.DeliveryError) as caught:
            self._run(fake)
        self.assertIn("does not bind", str(caught.exception))
        self.assertEqual(fake.queue_posts, 0)
        self.assertEqual(fake.write_log, [])

    def test_queue_rejection_disarms(self):
        fake = FakeBamboo(variables=self._disarmed(), queue_response={})
        with self.assertRaises(rd.DeliveryError):
            self._run(fake)
        self.assertEqual(fake.variables["approved_target"], rd.UNAPPROVED)
        self.assertEqual(fake.variables["approved_target_key_path"], rd.UNAPPROVED)

    def test_timeout_keeps_armed_then_reconcile_disarms_without_requeue(self):
        in_flight = {"lifeCycleState": "IN_PROGRESS", "deploymentState": "UNKNOWN"}
        fake = FakeBamboo(variables=self._disarmed(), result_pages=[dict(in_flight) for _ in range(3)])
        with self.assertRaises(rd.DeliveryError) as caught:
            self._run(fake)
        self.assertIn("UNKNOWN", str(caught.exception))
        self.assertEqual(fake.queue_posts, 1)
        self.assertEqual(fake.variables["approved_target"], "gateway3")
        state = rd.load_state("v0.2.27")
        self.assertFalse(state["pending_deployment"]["terminal"])
        self.assertEqual(state["pending_deployment"]["outcome"], "UNKNOWN")
        # a second deploy invocation must not queue again
        with self.assertRaises(rd.DeliveryError) as again:
            self._run(fake)
        self.assertIn("reconcile", str(again.exception))
        self.assertEqual(fake.queue_posts, 1)
        # reconciliation of the SAME result ID disarms after the terminal state
        fake.result_pages = [{"lifeCycleState": "FINISHED", "deploymentState": "SUCCESS"}]
        state = self._run(fake, command="reconcile")
        self.assertEqual(fake.queue_posts, 1)
        self.assertEqual(fake.variables["approved_target"], rd.UNAPPROVED)
        self.assertEqual(fake.variables["approved_target_key_path"], rd.UNAPPROVED)
        self.assertTrue(state["pending_deployment"]["terminal"])
        self.assertEqual(state["pending_deployment"]["outcome"], "SUCCESS")

    def test_in_flight_reconcile_does_not_disarm(self):
        fake = FakeBamboo(variables=self._disarmed(), result_pages=[
            {"lifeCycleState": "IN_PROGRESS", "deploymentState": "UNKNOWN"}])
        state = self._run(fake, command="reconcile", result_id=42237999)
        self.assertEqual(fake.queue_posts, 0)
        self.assertEqual(state["pending_deployment"]["outcome"], "IN_FLIGHT")
        self.assertEqual(fake.variables.get("approved_target", rd.UNAPPROVED), rd.UNAPPROVED)

    def test_reconcile_discovers_unique_result_for_version(self):
        fake = FakeBamboo(variables={"approved_target": "gateway3",
                                     "approved_target_key_path": "/data/sub2api-cd/keys/gateway3-deploy.ed25519"},
                          environment_results=[
                              {"id": 42237999, "versionId": 5001},
                              {"id": 42237000, "versionId": 4999},
                          ])
        state = rd.load_state("v0.2.27")
        state.pop("deployments", None)
        rd.save_state("v0.2.27", state)
        state = self._run(fake, command="reconcile")
        self.assertEqual(state["pending_deployment"]["result_id"], 42237999)
        self.assertEqual(fake.variables["approved_target"], rd.UNAPPROVED)

    def test_ambiguous_discovery_stops(self):
        fake = FakeBamboo(variables=self._disarmed(), environment_results=[
            {"id": 1, "versionId": 5001}, {"id": 2, "versionId": 5001}])
        with self.assertRaises(rd.DeliveryError) as caught:
            self._run(fake, command="reconcile")
        self.assertIn("uniquely", str(caught.exception))
        self.assertEqual(fake.queue_posts, 0)

    def test_missing_version_blocks(self):
        state = rd.load_state("v0.2.27")
        state.pop("version_id")
        rd.save_state("v0.2.27", state)
        fake = FakeBamboo(variables=self._disarmed())
        with self.assertRaises(rd.DeliveryError):
            self._run(fake)
        self.assertEqual(fake.queue_posts, 0)


class IntakeReconciliationTest(unittest.TestCase):
    def setUp(self):
        import argparse
        self._argparse = argparse
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self._saved = (rd.DELIVERY_DIR, rd.POLL_SECONDS, rd.POLL_ATTEMPTS, rd.bamboo_from_args)
        rd.DELIVERY_DIR = Path(tmp.name)
        rd.POLL_SECONDS, rd.POLL_ATTEMPTS = 0, 3
        self.addCleanup(self._restore)
        rd.save_state("v0.2.27", {"tag": "v0.2.27"})

    def _restore(self):
        (rd.DELIVERY_DIR, rd.POLL_SECONDS, rd.POLL_ATTEMPTS, rd.bamboo_from_args) = self._saved

    def _intake(self, fake):
        rd.bamboo_from_args = lambda args: fake
        return rd.cmd_intake(self._argparse.Namespace(
            tag="v0.2.27", bamboo_token_file=None, bamboo_cookie="JSESSIONID=x"))

    def test_build_letter_case_finished_accepted(self):
        fake = FakeBamboo(build_pages=[{"lifeCycleState": "Finished", "buildState": "Successful"}])
        state = self._intake(fake)
        self.assertEqual(fake.intake_posts, 1)
        self.assertEqual(state["intake_build"], 8)
        self.assertTrue(state["pending_intake"]["terminal"])

    def test_timeout_reconciles_same_build_without_requeue(self):
        fake = FakeBamboo(build_pages=[{"lifeCycleState": "In Progress"} for _ in range(3)])
        with self.assertRaises(rd.DeliveryError) as caught:
            self._intake(fake)
        self.assertIn("UNKNOWN", str(caught.exception))
        self.assertEqual(fake.intake_posts, 1)
        self.assertEqual(rd.load_state("v0.2.27")["pending_intake"]["build"], 8)
        fake.build_pages = [{"lifeCycleState": "FINISHED", "buildState": "Successful"}]
        state = self._intake(fake)
        self.assertEqual(fake.intake_posts, 1)
        self.assertEqual(state["intake_build"], 8)

    def test_failed_build_blocks(self):
        fake = FakeBamboo(build_pages=[{"lifeCycleState": "Finished", "buildState": "Failed"}])
        with self.assertRaises(rd.DeliveryError):
            self._intake(fake)
        self.assertNotIn("intake_build", rd.load_state("v0.2.27"))


class PlanPinsRestTest(unittest.TestCase):
    """Plan pins go over REST with a PAT (Bamboo 12.1.13 exposes the variables
    resource), every write is read back exactly, and the whole collection must
    hold exactly the intended pins with no duplicate row. The cookie-only admin
    ajax path stays reachable solely when that REST resource is absent."""

    def setUp(self):
        import argparse
        self._argparse = argparse
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self._saved = (rd.DELIVERY_DIR, rd.bamboo_from_args, rd.require_cookie_session,
                       rd._update_plan_variables_ajax, rd.read_plan_variables)
        rd.DELIVERY_DIR = Path(tmp.name)
        self.addCleanup(self._restore)
        self.state = {"tag": "v0.2.27", "commit": "a" * 40,
                      "archive_sha256": "b" * 64, "controller_sha256": "c" * 64,
                      "release_dir": "/data/sub2api-cd/releases/v0.2.27-aaaaaaaa"}
        rd.save_state("v0.2.27", dict(self.state))

    def _restore(self):
        (rd.DELIVERY_DIR, rd.bamboo_from_args, rd.require_cookie_session,
         rd._update_plan_variables_ajax, rd.read_plan_variables) = self._saved

    def _pins(self, fake, cookie=None):
        rd.bamboo_from_args = lambda args: fake
        return rd.cmd_pins(self._argparse.Namespace(
            tag="v0.2.27", bamboo_token_file=None, bamboo_cookie=cookie))

    def _expected(self):
        return {"release_tag": "v0.2.27", "release_commit": "a" * 40,
                "release_archive_sha256": "b" * 64,
                "release_archive_path": "/data/sub2api-cd/releases/v0.2.27-aaaaaaaa/release-bundle.tar.gz",
                "controller_sha256": "c" * 64}

    def test_pat_only_updates_all_five_pins_and_never_asks_for_cookie(self):
        def _no_cookie(bamboo):
            raise AssertionError("pins must not require an administrator cookie")
        rd.require_cookie_session = _no_cookie
        fake = FakeBamboo()
        state = self._pins(fake)
        self.assertEqual(state["pins"], "done")
        self.assertEqual(fake.plan_variables, self._expected())
        self.assertEqual([m for m, _, _ in fake.plan_write_log], ["PUT"] * 5)
        self.assertFalse([c for c in fake.calls if ".action" in c[1]])

    def test_missing_pin_is_created_with_post(self):
        fake = FakeBamboo(plan_variables={"release_tag": "v0.0.0"})
        self._pins(fake)
        methods = {name: method for method, name, _ in fake.plan_write_log}
        self.assertEqual(methods["release_tag"], "PUT")
        self.assertEqual(methods["controller_sha256"], "POST")
        self.assertEqual(fake.plan_variables, self._expected())

    def test_per_item_readback_mismatch_blocks_and_does_not_mark_done(self):
        fake = FakeBamboo(plan_readback_overrides={"release_tag": "v9.9.9"})
        with self.assertRaises(rd.DeliveryError):
            self._pins(fake)
        self.assertNotIn("pins", rd.load_state("v0.2.27"))

    def test_duplicate_collection_row_blocks(self):
        fake = FakeBamboo(plan_duplicate="release_tag")
        with self.assertRaises(rd.DeliveryError):
            self._pins(fake)
        self.assertNotIn("pins", rd.load_state("v0.2.27"))

    def test_collection_readback_mismatch_blocks(self):
        fake = FakeBamboo()
        rd.read_plan_variables = lambda bamboo: dict(self._expected(), release_tag="v9.9.9")
        with self.assertRaises(rd.DeliveryError):
            self._pins(fake)
        self.assertNotIn("pins", rd.load_state("v0.2.27"))

    def test_absent_rest_resource_with_pat_is_refused(self):
        fake = FakeBamboo(plan_rest=False)
        with self.assertRaises(rd.DeliveryError) as caught:
            self._pins(fake)
        self.assertIn("cookie", str(caught.exception))
        self.assertEqual(fake.plan_write_log, [])

    def test_absent_rest_resource_with_cookie_uses_legacy_ajax(self):
        seen = []
        rd._update_plan_variables_ajax = lambda bamboo, updates: seen.append(dict(updates))
        fake = FakeBamboo(plan_rest=False, cookie="JSESSIONID=x")
        state = self._pins(fake, cookie="JSESSIONID=x")
        self.assertEqual(state["pins"], "done")
        self.assertEqual(seen, [self._expected()])

    def test_pins_require_verified_controller_identity(self):
        rd.save_state("v0.2.27", {k: v for k, v in self.state.items() if k != "controller_sha256"})
        fake = FakeBamboo()
        with self.assertRaises(rd.DeliveryError) as caught:
            self._pins(fake)
        self.assertIn("controller", str(caught.exception))
        self.assertEqual(fake.plan_write_log, [])

    def test_read_plan_variables_rejects_non_list_and_duplicates(self):
        class Stub:
            def __init__(self, payload):
                self.payload = payload

            def request(self, method, path, **kwargs):
                return 200, self.payload
        self.assertEqual(rd.read_plan_variables(Stub('[{"name":"a","value":"1"}]')), {"a": "1"})
        with self.assertRaises(rd.DeliveryError):
            rd.read_plan_variables(Stub('{"name":"a"}'))
        with self.assertRaises(rd.DeliveryError):
            rd.read_plan_variables(Stub('[{"name":"a","value":"1"},{"name":"a","value":"2"}]'))


if __name__ == "__main__":
    unittest.main()
