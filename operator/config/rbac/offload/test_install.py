"""Verify the release artifacts without writing to a cluster."""

from pathlib import Path
import unittest
import json
import subprocess
import sys

import jinja2

import yaml

OPERATOR = Path(__file__).resolve().parents[3]


class Installation(unittest.TestCase):
    def test_controller_access_in_source_and_bundles(self):
        roles = ("forklift-controller-role", "forklift-populator-controller-role", "forklift-api-role")
        source = [OPERATOR / "config/rbac" / path for path in
                  ("forklift-controller_role.yaml", "populator-controller/role.yaml", "api/role.yaml")]
        for files in [source, *[[OPERATOR / f".{build}_manifests"]
                                for build in ("upstream", "downstream", "kustomized")]]:
            with self.subTest(build=files[0].name):
                installed = {}
                for path in files:
                    for doc in path.read_text().split("\n---\n"):
                        if "\nkind: ClusterRole\n" in doc:
                            role = yaml.safe_load(doc)
                            installed[role["metadata"]["name"]] = role["rules"]
                plan, populator, api = [installed[name] for name in roles]
                access = {resource for rule in plan if "rbac.authorization.k8s.io" in rule["apiGroups"]
                          for resource in rule["resources"]}
                self.assertEqual(access, {"roles", "rolebindings"})
                for rules in (plan, populator, api):
                    self.assertIn({"apiGroups": ["admissionregistration.k8s.io"],
                                   "resources": ["validatingwebhookconfigurations"],
                                   "resourceNames": ["forklift-api-offload"], "verbs": ["get"]}, rules)
                for rules in (plan, populator):
                    self.assertIn({"apiGroups": ["admissionregistration.k8s.io"],
                                   "resources": ["mutatingwebhookconfigurations"],
                                   "resourceNames": ["forklift-api-offload"], "verbs": ["get"]}, rules)
                self.assertIn({"apiGroups": [""], "resources": ["serviceaccounts"],
                               "resourceNames": ["forklift-populator"], "verbs": ["get"]}, populator)
                self.assertIn({"apiGroups": [""], "resources": ["nodes"], "verbs": ["get"]}, populator)
                self.assertIn({"apiGroups": ["forklift.konveyor.io"], "resources": ["networkmaps"],
                               "verbs": ["get"]}, api)

    def deployment(self, pool=None):
        env = jinja2.Environment(loader=jinja2.FileSystemLoader(
            OPERATOR / "roles/forkliftcontroller/templates"))
        env.filters["bool"] = bool
        values = dict(app_namespace="custom-install", app_name="custom",
                      populator_controller_deployment_name="custom-volume-populator-controller",
                      populator_controller_container_name="controller",
                      image_pull_policy="Always", feature_copy_offload=False,
                      lookup=lambda *_: "fixture")
        if pool is not None:
            values["controller_host_lease_namespace"] = pool
        return yaml.safe_load(env.get_template("populator/deployment-populator-controller.yml.j2").render(**values))

    def render(self, deployment, part):
        return subprocess.run(
            [sys.executable, str(Path(__file__).with_name("install.py")), part],
            input=json.dumps(deployment), text=True, capture_output=True)

    def test_worker_identity_uses_only_rescan_leases(self):
        for configured in (None, "my-rescans"):
            expected = configured or "forklift-custom-install-leases"
            deployment = self.deployment(configured)
            with self.subTest(pool=expected):
                namespace = json.loads(self.render(deployment, "namespace").stdout)
                self.assertEqual(namespace["metadata"]["name"], expected)
                resources = json.loads(self.render(deployment, "access").stdout)["items"]
                self.assertEqual([r["kind"] for r in resources], ["ServiceAccount", "Role", "RoleBinding"])
                worker, role, binding = resources
                self.assertEqual(worker["metadata"]["name"], "forklift-populator")
                self.assertEqual(worker["metadata"]["namespace"], "custom-install")
                self.assertFalse(worker["automountServiceAccountToken"])
                self.assertEqual(role["metadata"]["namespace"], expected)
                self.assertEqual(role["rules"], [{"apiGroups": ["coordination.k8s.io"],
                                                 "resources": ["leases"], "verbs": ["get", "create", "update"]}])
                self.assertEqual(binding["metadata"]["namespace"], expected)
                self.assertEqual(binding["roleRef"], {"apiGroup": "rbac.authorization.k8s.io",
                                                      "kind": "Role", "name": role["metadata"]["name"]})
                self.assertEqual(binding["subjects"], [{"kind": "ServiceAccount",
                                                       "name": "forklift-populator", "namespace": "custom-install"}])

    def test_no_grant_in_reserved_shared_or_invalid_namespace(self):
        for pool in ("custom-install", "default", "kube-system", "openshift-mtv", "", "space here", "x" * 64):
            with self.subTest(pool=pool):
                result = self.render(self.deployment(pool), "access")
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(result.stdout, "")

    def test_openshift_scheduling(self):
        templates = OPERATOR / "roles/forkliftcontroller/templates"
        path = "populator/worker-scc.yml.j2"
        tasks = (OPERATOR / "roles/forkliftcontroller/tasks/main.yml").read_text()
        self.assertIn(path, tasks)
        template = jinja2.Template((templates / path).read_text())
        scc = yaml.safe_load(template.render(app_namespace="custom-install"))
        self.assertEqual(scc["users"], ["system:serviceaccount:custom-install:forklift-populator"])
        self.assertEqual(scc["runAsUser"], {"type": "MustRunAs", "uid": 107})
        self.assertEqual(scc["fsGroup"]["ranges"], [{"min": 107, "max": 107}])
        self.assertFalse(scc["allowPrivilegedContainer"])
        self.assertFalse(scc["allowPrivilegeEscalation"])
        self.assertIn("ALL", scc["requiredDropCapabilities"])
        self.assertNotIn("hostPath", scc["volumes"])
        self.assertIn("persistentVolumeClaim", scc["volumes"])
        self.assertIn("projected", scc["volumes"])
        self.assertIn("secret", scc["volumes"])
