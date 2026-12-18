#!/usr/bin/env python3
"""Check legacy vSphere queues and writers or review grants on one destination."""

import argparse
import hashlib
import json
import re
import subprocess
import sys

RBAC = "rbac.authorization.k8s.io"
PV = "populator-pv-reader"
LEASE = "populator-lease-reader"
MTV = "openshift-mtv"
CACHE = "storage-array-secret"
EXPECTED_RULES = {
    PV: [{"apiGroups": [""], "resources": ["persistentvolumes"], "verbs": ["get"]}],
    LEASE: [
        {"apiGroups": ["coordination.k8s.io"], "resources": ["leases"],
         "verbs": ["get", "list", "watch", "create", "update"]},
        {"apiGroups": [""], "resources": ["secrets"], "resourceNames": [CACHE],
         "verbs": ["get", "update", "patch"]},
    ],
}


def kubectl(context, *args, body=None):
    result = subprocess.run(["kubectl", "--context", context, *args, "-o", "json"],
                            capture_output=True, text=True, check=True, input=body)
    return json.loads(result.stdout) if result.stdout.strip() else {}


def reference(ref):
    return f"{ref.get('namespace', '?')}/{ref.get('name', '?')}"


def queue(context):
    def resources(kind):
        return kubectl(context, "get", kind + ".forklift.konveyor.io", "-A")["items"]

    storage = {}
    for item in resources("storagemaps"):
        name = reference(item["metadata"])
        modes = ("vsphereXcopyConfig", "vsphereNfsCopyConfig", "csiVolumeImport")
        storage[name] = [mode for mode in modes for pair in item["spec"]["map"]
                         if mode in (pair.get("offloadPlugin") or {})]
        if storage[name]:
            print("StorageMap", name, item["metadata"]["uid"], *storage[name])

    blocked = False
    plans = {}
    for item in resources("plans"):
        name = reference(item["metadata"])
        spec = item["spec"]
        mapping = spec.get("map", {}).get("storage") or {}
        # Conversion-only Plans can omit storage. Unresolved references need review.
        plans[name] = bool(mapping.get("name") and storage.get(reference(mapping)) != [])
        if plans[name]:
            print("Plan", name, item["metadata"]["uid"], "StorageMap", reference(mapping),
                  "destination", reference(spec["provider"]["destination"]), spec["targetNamespace"])
            migration = item.get("status", {}).get("migration") or {}
            if migration.get("started") and not migration.get("completed"):
                blocked = True
                print("Active Plan", name)

    for item in resources("migrations"):
        plan = reference(item["spec"]["plan"])
        if not plans.get(plan, True):
            continue
        status = item.get("status") or {}
        state = "completed" if status.get("completed") else "active" if status.get("started") else "queued"
        print("Migration", reference(item["metadata"]), item["metadata"]["uid"], "Plan", plan, state)
        if state != "completed":
            blocked = True
    return int(blocked)


def writers(context, install):
    if not install:
        print("Supply the operator-managed installation namespace with --install.", file=sys.stderr)
        return 1
    controllers = kubectl(context, "get", "forkliftcontrollers.forklift.konveyor.io", "-n", install)["items"]
    if not controllers:
        print("No ForkliftController found. Check the installation manually.", file=sys.stderr)
        return 1
    blocked = False
    for controller in controllers:
        if controller["spec"].get("feature_copy_offload") != "false":
            print("Offload not disabled", install, controller["metadata"]["name"])
            blocked = True
    for resource in ("deployments.apps", "pods"):
        for item in kubectl(context, "get", resource, "-n", install)["items"]:
            if item.get("status", {}).get("phase") in ("Succeeded", "Failed"):
                continue
            spec = item["spec"] if resource == "pods" else item["spec"]["template"]["spec"]
            for container in spec["containers"]:
                for env in container.get("env", []):
                    if env["name"] in ("FEATURE_COPY_OFFLOAD", "VSPHERE_COPY_OFFLOAD_POPULATOR_IMAGE"):
                        print("Legacy setting present", install, resource, item["metadata"]["name"], env["name"])
                        blocked = True
    return int(blocked)


def inspect_grant(context, role, namespace):
    kind = "role" if namespace else "clusterrole"
    scope = ["-n", namespace] if namespace else []
    reader = kubectl(context, "get", kind + "." + RBAC, role, *scope, "--ignore-not-found")
    grant = kubectl(context, "get", kind + "binding." + RBAC, role + "-binding",
                    *scope, "--ignore-not-found")
    metadata = grant.get("metadata", {})
    return {
        "namespace": namespace,
        "roleUID": reader.get("metadata", {}).get("uid"),
        "roleVersion": reader.get("metadata", {}).get("resourceVersion"),
        "rules": reader.get("rules"),
        "aggregated": "aggregationRule" in reader,
        "roleRef": grant.get("roleRef"),
        "uid": metadata.get("uid"),
        "resourceVersion": metadata.get("resourceVersion"),
        "subjects": grant.get("subjects") or [],
    }


def ambiguous(role, grant, targets):
    if not grant["subjects"]:
        return False
    kind = "Role" if grant["namespace"] else "ClusterRole"
    subjects = [{"kind": "ServiceAccount", "name": "populator", "namespace": ns}
                for ns in targets]
    return (
        not all(grant[k] for k in ("uid", "resourceVersion", "roleUID", "roleVersion"))
        or grant["roleRef"] != {"apiGroup": RBAC, "kind": kind, "name": role}
        or grant["aggregated"]
        or grant["rules"] != EXPECTED_RULES[role]
        or any(subject not in subjects for subject in grant["subjects"])
    )


def revoke(context, grants):
    for name, grant in grants.items():
        if not grant["subjects"]:
            continue
        namespace = grant["namespace"]
        kind = "rolebinding" if namespace else "clusterrolebinding"
        scope = ["-n", namespace] if namespace else []
        patch = [
            {"op": "test", "path": "/metadata/uid", "value": grant["uid"]},
            {"op": "test", "path": "/metadata/resourceVersion", "value": grant["resourceVersion"]},
            {"op": "test", "path": "/subjects", "value": grant["subjects"]},
            {"op": "replace", "path": "/subjects", "value": []},
        ]
        updated = kubectl(context, "patch", kind + "." + RBAC, name, *scope,
                          "--type=json", "-p", json.dumps(patch))
        if updated.get("metadata", {}).get("uid") != grant["uid"] or updated.get("subjects"):
            print(f"Unexpected patch response for {name}. Review both bindings again.", file=sys.stderr)
            return 1
        print(f"Revoked subjects from {name}")
    return 0


def verify(args, grants):
    if not args.target or any(g["subjects"] for g in grants.values()):
        print("Supply historic target namespaces and revoke remaining grants first.", file=sys.stderr)
        return 1
    checks = [(None, EXPECTED_RULES[PV][0])]
    for namespace in sorted(set([MTV, *args.lease_namespace])):
        checks.extend((namespace, rule) for rule in EXPECTED_RULES[LEASE])

    failed = False
    for target in sorted(set(args.target)):
        user = f"system:serviceaccount:{target}:populator"
        groups = ["system:authenticated", "system:serviceaccounts", f"system:serviceaccounts:{target}"]
        for namespace, rule in checks:
            resource = rule["resources"][0]
            for verb in rule["verbs"]:
                attrs = {"verb": verb, "group": rule["apiGroups"][0], "version": "v1",
                         "resource": resource}
                if namespace:
                    attrs["namespace"] = namespace
                if "resourceNames" in rule:
                    attrs["name"] = rule["resourceNames"][0]
                review = {
                    "apiVersion": "authorization.k8s.io/v1", "kind": "SubjectAccessReview",
                    "spec": {"user": user, "groups": groups, "resourceAttributes": attrs},
                }
                result = kubectl(args.context, "create", "-f", "-", body=json.dumps(review))
                status = result.get("status", {})
                if status.get("allowed") is not False or status.get("evaluationError"):
                    failed = True
                    print(f"Access allowed or uncertain for {user} {json.dumps(attrs)}")
    if failed:
        return 1
    print("No named grants or effective legacy permissions found for the supplied targets.")
    return 0


def main(argv):
    try:
        return run(argv)
    except (OSError, subprocess.CalledProcessError, json.JSONDecodeError):
        print("kubectl failed. A write may have succeeded. Check context and preview again.",
              file=sys.stderr)
        return 1


def run(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["queue", "writers", "preview", "revoke", "verify"])
    parser.add_argument("--context", required=True)
    parser.add_argument("--install", help="installation namespace for the writers check")
    parser.add_argument("--target", action="append", default=[])
    parser.add_argument("--approve", help="digest of the reviewed preview")
    parser.add_argument("--lease-namespace", action="append", default=[],
                        help="additional historical lease namespace for verification")
    args = parser.parse_args(argv)
    if not args.context.strip():
        print("An explicit destination context is required.", file=sys.stderr)
        return 1
    for ns in args.target + args.lease_namespace:
        if len(ns) > 63 or not re.fullmatch("[a-z0-9]([-a-z0-9]*[a-z0-9])?", ns):
            print("Supply a valid namespace for each target and custom Lease namespace.", file=sys.stderr)
            return 1
    if args.action == "writers":
        return writers(args.context, args.install)
    if args.action == "queue":
        return queue(args.context)
    grants = {role + "-binding": inspect_grant(args.context, role, namespace)
              for role, namespace in [(PV, None), (LEASE, MTV)]}
    report = {"context": args.context, "targets": sorted(args.target), "grants": grants}
    issues = [role + "-binding" for role in EXPECTED_RULES
              if ambiguous(role, grants[role + "-binding"], args.target)]
    if issues:
        report["requiresAdminReview"] = issues
        print(json.dumps(report, indent=2))
        return 1
    if args.action == "verify":
        return verify(args, grants)
    report["approval"] = hashlib.sha256(json.dumps(report, sort_keys=True).encode()).hexdigest()
    if args.action == "revoke":
        if not args.target or args.approve != report["approval"]:
            print("Review a fresh preview with all confirmed targets before revoking.", file=sys.stderr)
            return 1
        return revoke(args.context, grants)
    print(json.dumps(report, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
