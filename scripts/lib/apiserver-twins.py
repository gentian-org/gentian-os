#!/usr/bin/env python3
# =============================================================================
# scripts/lib/apiserver-twins.py — the Cilium twins of the kernel's policies
# =============================================================================
# Cilium never lets an ipBlock select an address it attributes to the cluster
# (the kube-apiserver identity, reserved:host). Where the API server's
# endpoint is such an address -- Kubermatic's Tunneling expose strategy puts
# it on every node -- an egress rule that admits it by address matches
# nothing. The operator writes, beside every policy that does, a
# CiliumNetworkPolicy admitting the kube-apiserver entity on the same ports
# (internal/kernel/netpolicy/cilium_apiserver.go). The operator arrives at
# D-01; everything A-01 closes in before then would time out on the API
# server, so A-01 writes the same twins itself, and the operator takes them
# over unchanged.
#
# The rules here are APIServerTwin's, line for line: a policy that restricts
# egress gets a twin when one of its egress rules admits TCP to an address
# and port of the API server's endpoints by ipBlock (not excepted; its ports
# empty, unnamed and holding the port, or a port range holding it).
#
#   apiserver-twins.py <api>  < the policies as stored, a JSON List
#
#   <api>   "<address/prefix> ...<TAB><port> ..." as A-01 reads the Service
#           kubernetes' endpoints (_ns_kernel_policies_api_server)
#
# A twin is owned by its policy (by the stored object's uid), so it goes with
# it.
#
# Prints the twins as one JSON List, nothing else. No dependency beyond the
# standard library.
# =============================================================================
import ipaddress
import json
import sys

SUFFIX = "-apiserver"
TWIN_OF = "gentianos.io/apiserver-twin-of"
MANAGED_BY = ("app.kubernetes.io/managed-by", "gentian-os")


def restricts_egress(spec):
    types = spec.get("policyTypes") or []
    if "Egress" in types:
        return True
    return not types and bool(spec.get("egress"))


def ports_admit(ports, port):
    if not ports:
        return True
    for p in ports:
        if p.get("protocol", "TCP") != "TCP":
            continue
        if "port" not in p or p["port"] is None:
            return True
        # A named port names a container's port, not the API server's.
        if not isinstance(p["port"], int):
            if not str(p["port"]).isdigit():
                continue
        first = int(p["port"])
        last = int(p.get("endPort") or first)
        if first <= port <= last:
            return True
    return False


def holds(cidr, addr):
    try:
        return addr in ipaddress.ip_network(cidr, strict=False)
    except ValueError:
        return False


def rule_admits(rule, addr, port):
    if not ports_admit(rule.get("ports"), port):
        return False
    for peer in rule.get("to") or []:
        block = peer.get("ipBlock")
        if not block or not holds(block.get("cidr", ""), addr):
            continue
        if not any(holds(ex, addr) for ex in block.get("except") or []):
            return True
    return False


def twin(policy, addrs, ports):
    spec = policy.get("spec") or {}
    if not restricts_egress(spec):
        return None
    admitted = sorted({p for p in ports for a in addrs
                       for rule in spec.get("egress") or [] if rule_admits(rule, a, p)})
    if not admitted:
        return None
    meta = policy["metadata"]
    out = {
        "apiVersion": "cilium.io/v2",
        "kind": "CiliumNetworkPolicy",
        "metadata": {
            "name": meta["name"] + SUFFIX,
            "namespace": meta["namespace"],
            "labels": {MANAGED_BY[0]: MANAGED_BY[1], TWIN_OF: meta["name"]},
        },
        "spec": {
            "endpointSelector": spec.get("podSelector") or {},
            "enableDefaultDeny": {"ingress": False, "egress": False},
            "egress": [{
                "toEntities": ["kube-apiserver"],
                "toPorts": [{"ports": [{"port": str(p), "protocol": "TCP"} for p in admitted]}],
            }],
        },
    }
    if meta.get("uid"):
        out["metadata"]["ownerReferences"] = [{
            "apiVersion": "networking.k8s.io/v1",
            "kind": "NetworkPolicy",
            "name": meta["name"],
            "uid": meta["uid"],
        }]
    return out


def main():
    blocks, _, port_words = sys.argv[1].partition("\t")
    addrs = []
    for block in blocks.split():
        try:
            addrs.append(ipaddress.ip_network(block, strict=False).network_address)
        except ValueError:
            continue
    ports = sorted({int(p) for p in port_words.split() if p.isdigit()})
    items = []
    for doc in json.load(sys.stdin).get("items") or []:
        t = twin(doc, addrs, ports)
        if t:
            items.append(t)
    json.dump({"apiVersion": "v1", "kind": "List", "items": items}, sys.stdout)
    print()


if __name__ == "__main__":
    main()
