"""Exercise the release-admin CLI against a synthetic legacy installation."""

import contextlib
import io
import json
import subprocess
import unittest
from unittest.mock import patch

import containment

RBAC = "rbac.authorization.k8s.io"
PV = "populator-pv-reader"
LEASE = "populator-lease-reader"
MTV = "openshift-mtv"
TARGETS = ("east", "west")


class Rehearsal(unittest.TestCase):
    def setUp(self):
        self.objects = {}
        self.lists = {}
        self.mutations = []
        self.alternate_access = set()
        self.replace_on_patch = False
        self.restore_subjects = False
        for role, namespace, rules in (
            (PV, "", [{"apiGroups": [""], "resources": ["persistentvolumes"], "verbs": ["get"]}]),
            (LEASE, MTV, [
                {"apiGroups": ["coordination.k8s.io"], "resources": ["leases"],
                 "verbs": ["get", "list", "watch", "create", "update"]},
                {"apiGroups": [""], "resources": ["secrets"], "resourceNames": ["storage-array-secret"],
                 "verbs": ["get", "update", "patch"]},
            ]),
        ):
            kind = "Role" if namespace else "ClusterRole"
            binding = role + "-binding"
            self.objects[role] = {
                "kind": kind, "rules": rules,
                "metadata": {"uid": role + "-uid", "resourceVersion": "1", "name": role},
            }
            self.objects[binding] = {
                "kind": kind + "Binding",
                "roleRef": {"apiGroup": RBAC, "kind": kind, "name": role},
                "subjects": [{"kind": "ServiceAccount", "name": "populator", "namespace": ns}
                             for ns in TARGETS],
                "metadata": {"uid": binding + "-uid", "resourceVersion": "2", "name": binding,
                             "annotations": {"fixture": "private-metadata"}},
            }
            if namespace:
                self.objects[role]["metadata"]["namespace"] = namespace
                self.objects[binding]["metadata"]["namespace"] = namespace

    def kubectl(self, command, **kwargs):
        self.assertEqual(command[:3], ["kubectl", "--context", "legacy"])
        if command[3] == "get" and command[4] in self.lists:
            result = {"kind": "List", "items": self.lists[command[4]]}
            return subprocess.CompletedProcess(command, 0, json.dumps(result))
        if command[3] == "create":
            review = json.loads(kwargs["input"])
            self.assertEqual(review["kind"], "SubjectAccessReview")
            subject = review["spec"]
            ns = subject["user"].split(":")[2]
            self.assertEqual(subject["user"], f"system:serviceaccount:{ns}:populator")
            self.assertCountEqual(subject["groups"], ["system:authenticated", "system:serviceaccounts",
                                                       f"system:serviceaccounts:{ns}"])
            resource = subject["resourceAttributes"]
            grant = (ns, resource["verb"], resource.get("namespace"), resource["resource"],
                     resource.get("name"))
            review["status"] = {"allowed": grant in self.alternate_access}
            return subprocess.CompletedProcess(command, 0, json.dumps(review))
        action, kind, name = command[3:6]
        if name not in self.objects:
            self.assertEqual(action, "get")
            self.assertIn("--ignore-not-found", command)
            return subprocess.CompletedProcess(command, 0, "")
        obj = self.objects[name]
        self.assertEqual(kind, obj["kind"].lower() + "." + RBAC)
        ns = command[command.index("-n") + 1] if "-n" in command else None
        self.assertEqual(ns, obj["metadata"].get("namespace"))
        if action == "patch":
            if self.restore_subjects:
                return subprocess.CompletedProcess(command, 0, json.dumps(obj))
            if self.replace_on_patch:
                obj["metadata"]["uid"] = "replacement-uid"
            self.assertIn("--type=json", command)
            for op in json.loads(command[command.index("-p") + 1]):
                section = obj
                *parents, field = op["path"].lstrip("/").split("/")
                for parent in parents:
                    section = section[parent]
                if op["op"] == "test":
                    if section[field] != op["value"]:
                        raise subprocess.CalledProcessError(1, command)
                else:
                    self.assertEqual(op["op"], "replace")
                    section[field] = op["value"]
                    obj["metadata"]["resourceVersion"] = "3"
                    self.mutations.append(name)
        else:
            self.assertEqual(action, "get")
        return subprocess.CompletedProcess(command, 0, json.dumps(obj))

    def run_cli(self, action, *extra, success=True):
        out = io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(out), \
                patch("subprocess.run", self.kubectl):
            status = containment.main([action, "--context", "legacy", "--target", "east",
                                       "--target", "west", *extra])
        self.assertNotIn("private-metadata", out.getvalue())
        self.assertEqual(status == 0, success, out.getvalue())
        return out.getvalue()

    def test_preview_identifies_accumulated_grants_without_changing_them(self):
        report = json.loads(self.run_cli("preview"))
        for role in (PV, LEASE):
            binding = self.objects[role + "-binding"]
            grant = report["grants"][role + "-binding"]
            self.assertEqual(grant["roleRef"], binding["roleRef"])
            self.assertEqual(grant["rules"], self.objects[role]["rules"])
            self.assertEqual(grant["subjects"], binding["subjects"])
        self.assertEqual(report["grants"][LEASE + "-binding"]["namespace"], MTV)
        self.assertTrue(report["approval"])

    def test_revoke_only_the_reviewed_grants_twice(self):
        for _ in range(2):
            approval = json.loads(self.run_cli("preview"))["approval"]
            self.run_cli("revoke", "--approve", approval)
            for role in (PV, LEASE):
                self.assertFalse(self.objects[role + "-binding"]["subjects"])
                self.assertTrue(self.objects[role]["rules"])
        self.assertCountEqual(self.mutations, [PV + "-binding", LEASE + "-binding"])

    def test_admin_review_required_if_either_grant_is_ambiguous(self):
        binding = self.objects[LEASE + "-binding"]
        for obj, field, value in (
            (binding, "subjects", binding["subjects"] + [{"kind": "User", "name": "owner"}]),
            (binding, "subjects", [{"kind": "ServiceAccount", "namespace": "unknown", "name": "populator"}]),
            (binding, "roleRef", {"apiGroup": RBAC, "kind": "Role", "name": "custom"}),
            (self.objects[LEASE], "rules", [{"verbs": ["*"], "apiGroups": [""], "resources": ["secrets"]}]),
        ):
            with self.subTest(field=field, value=value), patch.dict(obj, {field: value}):
                report = json.loads(self.run_cli("preview", success=False))
                self.assertNotIn("approval", report)
                self.run_cli("revoke", "--approve", "bad", success=False)
                self.assertEqual(self.mutations, [])

    def test_effective_access_includes_deleted_accounts_and_custom_lease_namespaces(self):
        def verify(success):
            return self.run_cli("verify", "--lease-namespace", "locks", success=success)

        verify(False)
        self.run_cli("revoke", "--approve", json.loads(self.run_cli("preview"))["approval"])
        verify(True)
        for grant in (
            ("west", "get", None, "persistentvolumes", None),
            ("east", "update", "locks", "leases", None),
            ("west", "watch", MTV, "leases", None),
            ("east", "patch", MTV, "secrets", "storage-array-secret"),
            ("west", "get", "locks", "secrets", "storage-array-secret"),
        ):
            with self.subTest(grant=grant):
                self.alternate_access = {grant}
                self.assertIn(grant[0], verify(False))


    def test_no_plans_and_already_clean_destination(self):
        self.objects.clear()
        report = json.loads(self.run_cli("preview"))
        self.run_cli("revoke", "--approve", report["approval"])
        self.run_cli("verify")
        self.assertFalse(self.mutations)

    def test_concurrent_replacement_requires_fresh_review(self):
        approval = json.loads(self.run_cli("preview"))["approval"]
        self.objects[LEASE]["metadata"]["resourceVersion"] = "42"
        self.run_cli("revoke", "--approve", approval, success=False)
        self.replace_on_patch = True
        fresh = json.loads(self.run_cli("preview"))["approval"]
        self.run_cli("revoke", "--approve", fresh, success=False)
        self.assertFalse(self.mutations)

    def test_requires_explicit_nonempty_context(self):
        self.run_cli("preview", "--context", "", success=False)

    def test_queue_check_holds_old_and_retried_migrations_but_allows_ordinary_cdi(self):
        def metadata(name):
            return {"namespace": "plans", "name": name, "uid": name + "-uid"}

        maps, plans, migrations = [], [], []
        self.lists = {"storagemaps.forklift.konveyor.io": maps,
                      "plans.forklift.konveyor.io": plans,
                      "migrations.forklift.konveyor.io": migrations}
        offload = ("vsphereXcopyConfig", "vsphereNfsCopyConfig", "csiVolumeImport")
        for index, mode in enumerate((*offload, "cdi")):
            name = f"job-{index}"
            plugin = {"offloadPlugin": {mode: {"secretRef": "private-metadata"}}}
            maps.append({"metadata": metadata(name), "spec": {"map": [{} if mode == "cdi" else plugin]}})
            plans.append({"metadata": metadata(name), "spec": {
                "map": {"storage": metadata(name)}, "targetNamespace": "east",
                "provider": {"destination": metadata("remote")}}})
            migrations.append({"metadata": metadata(name), "spec": {"plan": metadata(name)},
                               "status": {"started": "2026-01-01T00:00:00Z"} if index == 0 else {}})
        pending = self.run_cli("queue", success=False)
        for name in ("job-0", "job-1", "job-2", "remote", "east"):
            self.assertIn(name, pending)
        self.assertNotIn("job-3", pending)
        for migration in migrations[:3]:
            migration["status"]["completed"] = "2026-01-01T00:01:00Z"
        self.run_cli("queue")
        migrations[2]["status"].clear()
        self.run_cli("queue", success=False)

    def test_old_writer_rollout_blocks_clearance_and_detects_reactivation(self):
        install = {"metadata": {"name": "forklift"}, "spec": {"feature_copy_offload": "true"}}
        template = {"containers": [{"env": [{"name": "FEATURE_COPY_OFFLOAD", "value": "true"}]}]}
        pod = {"metadata": {"name": "old-populator"}, "spec": {"containers": [{"env": [
            {"name": "VSPHERE_COPY_OFFLOAD_POPULATOR_IMAGE", "value": "private-metadata"}]}]}}
        self.lists = {
            "forkliftcontrollers.forklift.konveyor.io": [install],
            "deployments.apps": [{"metadata": {"name": "controller"},
                                  "spec": {"template": {"spec": template}}}],
            "pods": [pod],
        }

        def check(success):
            return self.run_cli("writers", "--install", "custom-mtv", success=success)

        check(False)
        install["spec"]["feature_copy_offload"] = "false"
        check(False)
        template["containers"][0]["env"].clear()
        self.assertIn("old-populator", check(False))
        self.lists["pods"].clear()
        check(True)
        install["spec"]["feature_copy_offload"] = "true"
        check(False)

    def test_rejects_empty_namespace_inputs(self):
        self.objects.clear()
        self.run_cli("verify", "--target", "", success=False)
        self.run_cli("verify", "--lease-namespace", "", success=False)

    def test_retained_grant_is_not_reported_as_revoked(self):
        approval = json.loads(self.run_cli("preview"))["approval"]
        self.restore_subjects = True
        self.run_cli("revoke", "--approve", approval, success=False)
        self.run_cli("verify", success=False)
