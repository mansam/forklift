#!/usr/bin/env python3
"""Render static worker RBAC from the installed populator Deployment JSON.

Create the namespace first. Stop if it already exists. Only create access
after checking the new namespace is dedicated to this installation's locks.
"""

import argparse
import json
import re
import sys


def render(deployment, part):
    namespace = deployment["metadata"]["namespace"]
    pod = deployment["spec"]["template"]["spec"]
    if deployment["kind"] != "Deployment" or pod.get("serviceAccountName") != "forklift-populator-controller":
        raise ValueError("expected the installed populator controller Deployment")
    pools = [env.get("value") for container in pod["containers"] for env in container.get("env", [])
             if env["name"] == "HOST_LEASE_NAMESPACE"]
    if len(pools) != 1 or not pools[0]:
        raise ValueError("expected exactly one explicit HOST_LEASE_NAMESPACE")
    pool = pools[0]
    for name in (namespace, pool):
        if not re.fullmatch(r"[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?", name):
            raise ValueError("invalid namespace")
    if pool in (namespace, "default") or pool.startswith(("kube-", "openshift-")):
        raise ValueError("rescan Leases require a new dedicated namespace")
    if part == "namespace":
        return {"apiVersion": "v1", "kind": "Namespace",
                "metadata": {"name": pool, "labels": {"forklift.konveyor.io/rescan-for": namespace}}}

    rbac = "rbac.authorization.k8s.io"
    worker = {"name": "forklift-populator", "namespace": namespace}
    role = {"name": "forklift-rescan", "namespace": pool}
    return {"apiVersion": "v1", "kind": "List", "items": [
        {"apiVersion": "v1", "kind": "ServiceAccount", "metadata": worker,
         "automountServiceAccountToken": False},
        {"apiVersion": rbac + "/v1", "kind": "Role", "metadata": role,
         "rules": [{"apiGroups": ["coordination.k8s.io"], "resources": ["leases"],
                    "verbs": ["get", "create", "update"]}]},
        {"apiVersion": rbac + "/v1", "kind": "RoleBinding", "metadata": role,
         "roleRef": {"apiGroup": rbac, "kind": "Role", "name": role["name"]},
         "subjects": [{"kind": "ServiceAccount", **worker}]},
    ]}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("part", choices=("namespace", "access"))
    args = parser.parse_args()
    try:
        print(json.dumps(render(json.load(sys.stdin), args.part), indent=2))
    except (KeyError, TypeError, ValueError) as exc:
        parser.error(str(exc))
