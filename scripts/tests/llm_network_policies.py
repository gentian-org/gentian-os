#!/usr/bin/env python3
# =============================================================================
# scripts/tests/llm_network_policies.py — the model gateway's namespace, held
# to what store_network_policies.py holds the four stores to.
#
# The namespace is not one server but four pod sets -- the gateway, its
# PostgreSQL, its cache and the mock model server -- and each carries a
# NetworkPolicy of its own. Rendered with helm, no cluster: the LLM
# ApplicationSet (for the parameters Argo CD passes the chart) and the chart
# (for the pods and the policies). The clients are the rows of
# scripts/tests/store-clients.yaml whose store is `llm`, each naming the
# `server` it connects to.
#
#   llm_network_policies.py shape     each policy against its server
#   llm_network_policies.py clients   each policy against its clients
#   llm_network_policies.py wiring    what the policies lean on
#   llm_network_policies.py off       the switch, and the mock
#   llm_network_policies.py console   the gateway's console, off unless asked for
#   llm_network_policies.py vllm      a model served on the cluster's GPUs
#   llm_network_policies.py egress    what the pods that call out may reach
#   llm_network_policies.py operator  the switch, as the operator is told it
# =============================================================================
import re
import sys
import tempfile
from pathlib import Path

import yaml

from store_network_policies import (CLIENTS, CNPG_INSTANCE_PORTS, FUNCTION, NAME_LABEL, ROOT, Failure, admitted, appsets,
                                    cnpg_instance_labels, cnpg_job_labels, helm, layout, match_labels, matches,
                                    namespace_of, policies_of, rules)

STORE = "llm"
SERVERS = ("gateway", "database", "cache", "mock")

# The policy that guards each server, by name.
POLICY = {
    "gateway": "llm-gateway-ingress",
    "database": "llm-database-ingress",
    "cache": "llm-cache-ingress",
    "mock": "llm-mock-ingress",
}

# The workload each server is, in the chart.
WORKLOAD = {
    "gateway": ("Deployment", "litellm-proxy"),
    "database": ("Cluster", "litellm-db"),
    "cache": ("Deployment", "llm-cache"),
    "mock": ("Deployment", "vllm-inference"),
}

# Ports a server's pods declare that no policy lists, and why.
CLOSED = {
    "database": {9187: "metrics: nothing the platform runs scrapes it"},
}

# A claim that switches the gateway's console on (spec.llm.console.enabled),
# as the chart reads it: the claim is a values file of the Application. A row
# of the table marked `when: console` is a client only then.
CONSOLE_ON = ("--set", "spec.llm.console.enabled=true")

# The port an app is handed and its kernel-access policy opens
# (internal/modelgateway Port; the Go test of the client table holds the
# table's row to it).
GATEWAY_PORT = 4000

# A claim with an instance on GPUs and two providers (scripts/tests/llm_models.py).
MODELS_CLAIM = "crossplane/tests/unit/schema/valid/cluster-llm-models.yaml"


def application(*extra):
    """What the LLM ApplicationSet deploys: the chart's path, its namespace
    and the Helm parameters Argo CD passes it."""
    sets = [d for d in appsets("--set-string", "llmEnabled=true", *extra)
            if d.get("kind") == "ApplicationSet" and d["metadata"]["name"] == "gentian-llm"]
    if len(sets) != 1:
        raise Failure("no gentian-llm ApplicationSet rendered for a cluster that serves models")
    spec = sets[0]["spec"]
    stage, app = None, None
    for generator in spec["generators"][0]["matrix"]["generators"]:
        item = generator["list"]["elements"][0]
        stage = item.get("env", stage)
        app = item.get("app", app)
    template = spec["template"]["spec"]
    # Two sources: the chart, and the deployments repository the Cluster claim
    # is handed to the chart from, as a values file.
    charts = [s for s in template["sources"] if "path" in s]
    refs = [s for s in template["sources"] if "ref" in s]
    if len(charts) != 1 or len(refs) != 1 or len(template["sources"]) != 2:
        raise Failure("the gentian-llm ApplicationSet no longer has one chart source and one reference source")
    chart = charts[0]
    params = {p["name"]: p["value"].replace("{{.env}}", stage) for p in chart["helm"]["parameters"]}
    return {
        "path": chart["path"].replace("{{.app}}", app),
        "namespace": template["destination"]["namespace"],
        "params": params,
        "valueFiles": chart["helm"].get("valueFiles") or [],
        "reference": refs[0],
    }


def render(app, *extra):
    args = ["llm", app["path"], "-n", app["namespace"]]
    for name, value in app["params"].items():
        args += ["--set", f"{name}={value}"]
    return helm(*args, *extra)


def pods(docs):
    """Every pod set the chart starts: name -> labels and declared ports."""
    out = {}
    for d in docs:
        kind, name = d.get("kind"), d["metadata"]["name"]
        if kind == "Cluster":
            # CloudNativePG builds these pods, not the chart: pinned, as for
            # the tenants' PostgreSQL (store_network_policies.py).
            out[(kind, name)] = {"labels": cnpg_instance_labels(name), "ports": dict(CNPG_INSTANCE_PORTS)}
            out[("Job", name + "-1-initdb")] = {"labels": cnpg_job_labels(name), "ports": {}}
            continue
        if kind not in ("Deployment", "StatefulSet", "DaemonSet", "Job", "CronJob"):
            continue
        template = d["spec"]["jobTemplate"]["spec"]["template"] if kind == "CronJob" else d["spec"]["template"]
        ports = {}
        for c in template["spec"].get("initContainers", []) + template["spec"]["containers"]:
            for p in c.get("ports") or []:
                if p.get("protocol", "TCP") != "TCP":
                    raise Failure(f"{name} declares a port that is not TCP: {p}")
                ports[p.get("name", str(p["containerPort"]))] = p["containerPort"]
        out[(kind, name)] = {"labels": template["metadata"].get("labels") or {}, "ports": ports}
    return out


def by_name(docs):
    """The ingress policies, by name."""
    return {p["metadata"]["name"]: p for p in policies_of(docs) if p["spec"].get("policyTypes") != ["Egress"]}


def egress_by_name(docs):
    """The egress policies, by name."""
    return {p["metadata"]["name"]: p for p in policies_of(docs) if p["spec"].get("policyTypes") == ["Egress"]}


# What the egress rules to the internet leave out: everything that is not a
# public IPv4 unicast address, as the operator's rule for a component that
# talks to a store (internal/controller/store_offer.go, storeEgressExcept).
PUBLIC_EXCEPT = {"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
                 "172.16.0.0/12", "192.168.0.0/16", "224.0.0.0/3"}


def egress_rules(policy):
    """Each egress rule as (ports, peers); a rule without ports admits every
    port, one without peers every destination."""
    out = []
    for rule in policy["spec"].get("egress") or []:
        out.append(({(p.get("protocol", "TCP"), p["port"]) for p in rule.get("ports") or []}, rule.get("to") or []))
    return out


def reaches(policy, ns, ns_labels, pod_labels, port, own_ns):
    """Whether the policy lets its pods open this port of this pod."""
    for ports, peers in egress_rules(policy):
        if ports and ("TCP", port) not in ports:
            continue
        if not peers:
            return True
        for peer in peers:
            if "ipBlock" in peer:
                continue
            if "namespaceSelector" in peer:
                if not matches(match_labels(peer["namespaceSelector"], "a peer's namespace"), ns_labels):
                    continue
            elif ns != own_ns:
                continue
            if "podSelector" in peer and not matches(match_labels(peer["podSelector"], "a peer's pods"), pod_labels):
                continue
            return True
    return False


def internet(policy):
    """The ports the policy opens to public addresses, refusing a block that
    is wider than the public IPv4 space."""
    out = set()
    for ports, peers in egress_rules(policy):
        for peer in peers:
            block = peer.get("ipBlock")
            if block is None:
                continue
            if block.get("cidr") != "0.0.0.0/0" or set(block.get("except") or []) != PUBLIC_EXCEPT:
                raise Failure(f"{policy['metadata']['name']} opens {block}, not the public IPv4 space")
            if not ports:
                raise Failure(f"{policy['metadata']['name']} opens every port to the internet")
            out |= ports
    return out


def check_shape():
    app = application()
    docs = render(app)
    workloads = pods(docs)
    policies = by_name(docs)
    if set(policies) != set(POLICY.values()):
        raise Failure(f"the chart renders the policies {sorted(policies)}, want {sorted(POLICY.values())}")

    # Every pod set that listens is somebody's server: one the chart gains
    # without a policy would be open while the namespace reads as closed.
    serving = {key for key, pod in workloads.items() if pod["ports"]}
    if serving != set(WORKLOAD.values()):
        raise Failure(f"the chart's listening pod sets are {sorted(serving)}; this test knows {sorted(WORKLOAD.values())}")

    services = [d for d in docs if d.get("kind") == "Service"]
    for server in SERVERS:
        policy, pod = policies[POLICY[server]], workloads[WORKLOAD[server]]
        where = f"{POLICY[server]}:"
        if policy["metadata"].get("namespace") != app["namespace"]:
            raise Failure(f"{where} it is in {policy['metadata'].get('namespace')}, the server in {app['namespace']}")
        if policy["spec"].get("policyTypes") != ["Ingress"]:
            raise Failure(f"{where} it must restrict ingress and say nothing about egress")
        if (policy["metadata"].get("annotations") or {}).get("argocd.argoproj.io/sync-wave") != "-1":
            raise Failure(f"{where} it is not synced before the server it guards (sync wave -1)")
        selector = match_labels(policy["spec"]["podSelector"], where)
        if not selector:
            raise Failure(f"{where} it selects every pod of the namespace")
        if not matches(selector, pod["labels"]):
            raise Failure(f"{where} its selector {selector} does not match the server, labelled {pod['labels']}")
        for key, other in workloads.items():
            if key != WORKLOAD[server] and matches(selector, other["labels"]):
                raise Failure(f"{where} it also selects {key[1]}, which is not its server")

        served = set(pod["ports"].values())
        listed = set().union(*(ports for ports, _ in rules(policy)))
        closed = set(CLOSED.get(server, {}))
        if listed & closed:
            raise Failure(f"{where} ports {sorted(listed & closed)} are both listed and recorded as closed")
        if served - listed - closed:
            raise Failure(f"{where} the server declares ports {sorted(served - listed - closed)} that are neither listed nor recorded as closed")
        if listed - served:
            raise Failure(f"{where} it lists ports {sorted(listed - served)} the server does not declare")
        if closed - served:
            raise Failure(f"{where} ports {sorted(closed - served)} are recorded as closed and the server does not declare them")

        # A Service that renames a port would make the policy's number the
        # wrong one: Calico matches the pod's port.
        for s in services:
            if not matches(s["spec"].get("selector") or {"<none>": ""}, pod["labels"]):
                continue
            for p in s["spec"]["ports"]:
                target = p.get("targetPort", p["port"])
                if pod["ports"].get(target, target) != p["port"]:
                    raise Failure(f"Service {s['metadata']['name']} port {p['port']} reaches the pod on {pod['ports'].get(target, target)}")

        name_peers = {
            match_labels(peer["namespaceSelector"], "a peer's namespace").get(NAME_LABEL)
            for _, peers in rules(policy) for peer in peers if "namespaceSelector" in peer
        } - {None}
        unknown = name_peers - set(layout())
        if unknown:
            raise Failure(f"{where} it names namespaces {sorted(unknown)} that kernel/namespaces.yaml does not have")


def check_clients():
    namespaces = layout()
    table = yaml.safe_load(CLIENTS.read_text())
    problems = []
    for row in table["clients"] + table["denied"]:
        if row["store"] == STORE and row.get("server") not in SERVERS:
            problems.append(f"{row['client']}: names no server of {SERVERS}")
        if row["store"] == STORE and row.get("when", "console") != "console":
            problems.append(f"{row['client']}: `when: {row['when']}` is not a condition this test knows")
    conditional = [c for c in table["clients"] if c["store"] == STORE and c.get("when") == "console"]
    if [c["server"] for c in conditional] != ["gateway"]:
        problems.append(f"{CLIENTS.name} must name exactly one client that comes with the console, at the gateway")
    if problems:
        raise Failure("\n        ".join(problems))
    # Two clusters: one whose claim says nothing about the console, and one
    # that switches it on. A client that comes with the console is admitted
    # on the second and refused on the first.
    for console, extra in ((False, ()), (True, CONSOLE_ON)):
        policies = by_name(render(application(), *extra))
        said = "the console on" if console else "the console off"
        for server in SERVERS:
            policy = policies[POLICY[server]]
            rows = [c for c in table["clients"] if c["store"] == STORE and c["server"] == server]
            wanted = [c for c in rows if console or c.get("when") != "console"]
            refused = [c for c in table["denied"] if c["store"] == STORE and c["server"] == server]
            refused += [c for c in rows if c.get("when") == "console" and not console]
            if not wanted or not refused:
                raise Failure(f"{CLIENTS.name} lists no client, or nothing to refuse, for the {server} of {STORE}")
            for c in wanted:
                name, labels = namespace_of(c, namespaces)
                if not admitted(policy, name, labels, c.get("podLabels") or {}, c["port"]):
                    problems.append(f"NOT ADMITTED to the {server} with {said}: {c['client']} ({name}, port {c['port']})")
            for c in refused:
                name, labels = namespace_of(c, namespaces)
                if admitted(policy, name, labels, c.get("podLabels") or {}, c["port"]):
                    problems.append(f"ADMITTED to the {server} with {said}: {c['client']} ({name}, port {c['port']})")
            # Every source a rule names is somebody's.
            for ports, peers in rules(policy):
                for peer in peers:
                    one = {"metadata": policy["metadata"],
                           "spec": {"ingress": [{"from": [peer], "ports": [{"protocol": "TCP", "port": p} for p in ports]}]}}
                    used = False
                    for c in wanted:
                        name, labels = namespace_of(c, namespaces)
                        used = used or admitted(one, name, labels, c.get("podLabels") or {}, c["port"])
                    if not used:
                        problems.append(f"{POLICY[server]} admits {peer} on {sorted(ports)} with {said} and {CLIENTS.name} names no client that comes that way")
    if problems:
        raise Failure("\n        ".join(problems))


def check_wiring():
    namespaces = layout()
    app = application()
    params = app["params"]
    if namespaces.get(app["namespace"], {}).get(FUNCTION) != STORE:
        raise Failure(f"the LLM ApplicationSet deploys into {app['namespace']}, which is not the llm namespace")
    if params.get("servicesNamespace") != app["namespace"]:
        raise Failure(f"servicesNamespace is {params.get('servicesNamespace')!r}, the destination {app['namespace']!r}")
    if params.get("networkPolicy.enabled") != "true":
        raise Failure(f"the ApplicationSet passes networkPolicy.enabled={params.get('networkPolicy.enabled')!r} by default")
    for key in ("control", "data", "edge", "authentication"):
        value = params.get(f"networkPolicy.namespaces.{key}")
        if namespaces.get(value, {}).get(FUNCTION) != key:
            raise Failure(f"networkPolicy.namespaces.{key} is {value!r}, which is not the {key} namespace")
    # The chart rendered by hand into the same namespace, with its own
    # defaults, is the same set of policies.
    by_hand = by_name(helm("llm", app["path"], "-n", app["namespace"], "--set", f"servicesNamespace={app['namespace']}"))
    passed = by_name(render(app))
    if {n: p["spec"] for n, p in by_hand.items()} != {n: p["spec"] for n, p in passed.items()}:
        raise Failure("the chart's own defaults render different policies from the ones the ApplicationSet's parameters do")
    # The gateway's port is the one an app is handed.
    gateway = passed[POLICY["gateway"]]
    if set().union(*(ports for ports, _ in rules(gateway))) != {GATEWAY_PORT}:
        raise Failure(f"the gateway's policy does not admit exactly port {GATEWAY_PORT}")
    table = yaml.safe_load(CLIENTS.read_text())
    apps = [c for c in table["clients"] if c["store"] == STORE and c.get("built") == "tenant-app-llm"]
    if len(apps) != 1 or apps[0]["port"] != GATEWAY_PORT or apps[0]["server"] != "gateway":
        raise Failure("the table does not name the declaring app as a client of the gateway on its port")
    # The Envoy pods carry the label the rule selects them by: the edge's own
    # chart spreads them by it.
    proxy = (ROOT / "kernel/manifests/gateway/chart/templates/envoyproxy.yaml").read_text()
    if "app.kubernetes.io/name: envoy" not in proxy:
        raise Failure("the edge chart no longer selects the Gateway's pods by app.kubernetes.io/name=envoy; "
                      "read what Envoy Gateway labels them with before trusting the gateway's rule for the edge")


def check_off():
    for extra in (["--set-string", "storeNetworkPolicies=false"], ["--set", "storeNetworkPolicies=false"]):
        app = application(*extra)
        if app["params"].get("networkPolicy.enabled") != "false":
            raise Failure(f"switched off with {extra[0]}, the ApplicationSet still passes "
                          f"networkPolicy.enabled={app['params'].get('networkPolicy.enabled')!r}")
        left = policies_of(render(app))
        if left:
            raise Failure("NetworkPolicies are rendered with the switch off")
    # A cluster with GPUs runs no mock model server, and no policy for one.
    # Whether it has GPUs is the claim's to say, which the chart is handed.
    docs = render(application(), "--set", "spec.llm.gpuAcceleration=true")
    if WORKLOAD["mock"] in pods(docs):
        raise Failure("the mock model server is rendered on a cluster with GPUs")
    if set(by_name(docs)) != set(POLICY.values()) - {POLICY["mock"]}:
        raise Failure(f"with GPUs the chart renders the policies {sorted(by_name(docs))}")
    # A cluster that serves no models has no ApplicationSet at all.
    if [d for d in appsets() if d.get("kind") == "ApplicationSet" and d["metadata"]["name"] == "gentian-llm"]:
        raise Failure("the LLM ApplicationSet is rendered for a cluster that serves no models")


def check_operator():
    """The operator writes the database's egress policy (llm-database-egress)
    by the switch the chart renders its own by: the bootstrap chart hands both
    the same value, and the operator's Deployment carries it as
    STORE_NETWORK_POLICIES. The chart renders no policy of that name."""
    with tempfile.TemporaryDirectory() as tmp:
        ns_values = Path(tmp) / "namespaces.yaml"
        body = (ROOT / "kernel/namespaces.yaml").read_text()
        ns_values.write_text("namespaces:\n" + "".join("  " + line for line in body.splitlines(True)))
        pins = Path(tmp) / "versions.yaml"
        body = (ROOT / "versions.yaml").read_text()
        pins.write_text("versions:\n" + "".join("  " + line for line in body.splitlines(True)))
        for passed, want in ((None, "true"), (("--set-string", "storeNetworkPolicies=false"), "false"),
                             (("--set", "storeNetworkPolicies=false"), "false"),
                             (("--set-string", "storeNetworkPolicies=true"), "true")):
            docs = helm("boot", "kernel/bootstrap/chart", "-f", str(ns_values), "-f", str(pins), "-f", "kernel/platforms.yaml",
                        "--set-string", "appsets.enabled=true", "--set-string", "operator.enabled=true",
                        "--set-string", "operator.tag=develop-abc1234", "--set-string", "spec.kernelDomain=k.example",
                        "--set-string", "cluster=c", "--set-string", "spec.certificates.dnsProvider=cloudflare", *(passed or ()))
            apps = {d["metadata"]["name"]: d for d in docs if d.get("kind") == "Application"}
            appsets_got = apps["gentian-appsets"]["spec"]["source"]["helm"]["valuesObject"].get("storeNetworkPolicies")
            source = next(s for s in apps["gentian-os"]["spec"]["sources"] if s.get("path") == "charts/gentian-os")
            values = Path(tmp) / "operator.yaml"
            values.write_text(yaml.safe_dump(source["helm"]["valuesObject"]))
            env = None
            for doc in helm("gentian-os", "charts/gentian-os", "-n", "kernel-control", "-f", str(values)):
                if doc.get("kind") == "Deployment" and doc["metadata"]["name"] == "gentian-os":
                    env = {e["name"]: e.get("value") for e in doc["spec"]["template"]["spec"]["containers"][0]["env"]}
            if env is None:
                raise Failure("the operator's chart renders no Deployment gentian-os")
            told = env.get("STORE_NETWORK_POLICIES")
            if appsets_got != want or told != want:
                raise Failure(f"bootstrap chart {' '.join(passed or ()) or '(default)'}: the ApplicationSets are handed "
                              f"{appsets_got!r} and the operator is told {told!r}, want {want!r} for both")
    if "llm-database-egress" in by_name(render(application())):
        raise Failure("the chart renders llm-database-egress, which the operator writes")


def edge_peers(policy, edge):
    """The sources a policy admits from the edge namespace."""
    return [peer for _, peers in rules(policy) for peer in peers
            if match_labels(peer.get("namespaceSelector") or {}, "a peer's namespace").get(NAME_LABEL) == edge]


def check_console():
    """The gateway's console is a claim decision, off unless the claim says
    true: without it nothing of the edge reaches the gateway."""
    edge = [name for name, labels in layout().items() if labels.get(FUNCTION) == "edge"]
    if len(edge) != 1:
        raise Failure(f"the layout has the edge namespaces {edge}")
    edge = edge[0]
    # The chart reads the claim, which the Application hands it as a values
    # file: a commit to the claim is what switches the rule, in both
    # directions, and no parameter of the ApplicationSet stands over it.
    app = application()
    if not app["valueFiles"]:
        raise Failure("the LLM ApplicationSet hands the chart no claim")
    for name in app["params"]:
        if name.startswith("console") or name.startswith("spec."):
            raise Failure(f"the ApplicationSet passes {name} as a parameter, over the claim's llm.console.enabled")
    claims = (
        ("spec:\n  kernelDomain: example.org\n", False),
        ("spec:\n  llm:\n    enabled: true\n", False),
        ("spec:\n  llm:\n    enabled: true\n    console: {}\n", False),
        ("spec:\n  llm:\n    enabled: true\n    console:\n      enabled: false\n", False),
        ("spec:\n  llm:\n    enabled: true\n    console:\n      enabled: true\n", True),
    )
    for text, want in claims:
        with tempfile.NamedTemporaryFile("w", suffix=".yaml") as f:
            f.write(text)
            f.flush()
            gateway = by_name(render(app, "-f", f.name))[POLICY["gateway"]]
        peers = edge_peers(gateway, edge)
        if not want and peers:
            raise Failure(f"for the claim {text!r} the gateway admits the edge: {peers}")
        if want:
            if len(peers) != 1 or match_labels(peers[0].get("podSelector") or {}, "the edge's pods") != {"app.kubernetes.io/name": "envoy", "gateway.envoyproxy.io/owning-gatewayclass": "gentian-envoy"}:
                raise Failure(f"with the console on the gateway must admit the Gateway's Envoy pods and nothing else of the edge: {peers}")
    # The chart's own default is off as well: rendered by hand, no edge.
    by_hand = by_name(helm("llm", app["path"], "-n", app["namespace"], "--set", f"servicesNamespace={app['namespace']}"))
    if edge_peers(by_hand[POLICY["gateway"]], edge):
        raise Failure("the chart's own defaults admit the edge to the gateway")
    # No other server of the namespace is the edge's business, either way.
    for extra in ((), CONSOLE_ON):
        policies = by_name(render(app, *extra))
        for server in SERVERS:
            if server != "gateway" and edge_peers(policies[POLICY[server]], edge):
                raise Failure(f"{POLICY[server]} admits the edge")
    # Nothing of the installer carries the switch: a value passed from an
    # install run would hold the rule to what the claim said then.
    for path in ("scripts/steps/B-01-bootstrap-apps.sh", "kernel/bootstrap/chart/values.yaml",
                 "kernel/bootstrap/chart/templates/root-appsets.yaml", "kernel/appsets/values.yaml",
                 "kernel/appsets/templates/appsets.yaml", "kernel/appsets/raw/09c-llm.yaml"):
        if "llmConsoleEnabled" in (ROOT / path).read_text() or "llm.console.placeholder" in (ROOT / path).read_text():
            raise Failure(f"{path} carries the console switch from the install run to the gateway's chart")


def check_vllm():
    """An instance the claim lists is a pod of this namespace, and the gateway
    is the one client its policy admits: no tenant, no edge, no other pod."""
    app = application()
    docs = render(app, "--set", "spec.llm.gpuAcceleration=true",
                  "--set", "spec.llm.instances[0].name=qwen",
                  "--set", "spec.llm.instances[0].modelId=Qwen/Qwen2.5-7B-Instruct")
    policy = by_name(docs).get("llm-vllm-ingress")
    if policy is None:
        raise Failure("an instance is rendered without the policy llm-vllm-ingress")
    instance = pods(docs).get(("Deployment", "vllm-qwen-inference"))
    if instance is None:
        raise Failure("the instance's Deployment vllm-qwen-inference is not rendered")
    if not matches(match_labels(policy["spec"]["podSelector"], "llm-vllm-ingress"), instance["labels"]):
        raise Failure("llm-vllm-ingress does not select the instance's pods")
    if set(instance["ports"].values()) != {8000}:
        raise Failure(f"the instance declares the ports {instance['ports']}, the policy opens 8000")
    gateway = pods(docs)[WORKLOAD["gateway"]]["labels"]
    ns = app["namespace"]
    own = {NAME_LABEL: ns}
    if not admitted(policy, ns, own, gateway, 8000):
        raise Failure("the gateway is not admitted to the instance")
    if admitted(policy, ns, own, {"app": "llm-cache"}, 8000):
        raise Failure("a pod of the namespace other than the gateway is admitted to the instance")
    if admitted(policy, "tenant-acme", {NAME_LABEL: "tenant-acme", "gentianos.io/tier": "tenant"}, gateway, 8000):
        raise Failure("a tenant's pod is admitted to the instance")


def check_egress():
    # The list is the operator's for a store's way out, read where it is kept.
    go = (ROOT / "internal/controller/store_offer.go").read_text()
    block = go[go.index("var storeEgressExcept = []string{"):]
    block = block[:block.index("}")]
    if set(re.findall(r'"([0-9./]+)"', block)) != PUBLIC_EXCEPT:
        raise Failure("the public address space here and the operator's for a store differ (store_offer.go)")
    app = application()
    ns = app["namespace"]
    own = {NAME_LABEL: ns}
    edge = [name for name, labels in layout().items() if labels.get(FUNCTION) == "edge"][0]
    identity = [name for name, labels in layout().items() if labels.get(FUNCTION) == "authentication"][0]
    for policy in policies_of(render(app, "-f", MODELS_CLAIM)) + policies_of(render(app)):
        if (policy["metadata"].get("annotations") or {}).get("argocd.argoproj.io/sync-wave") != "-1":
            raise Failure(f"{policy['metadata']['name']} is not synced before the pods (sync wave -1)")

    # Without a provider and without GPUs: the gateway reaches its database,
    # its cache, the model servers and Keycloak, and nothing outside the
    # cluster; the mock and the cache reach nothing.
    docs = render(app)
    workloads = pods(docs)
    egress = egress_by_name(docs)
    if set(egress) != {"llm-gateway-egress", "llm-mock-egress", "llm-cache-egress"}:
        raise Failure(f"without GPUs and providers the egress policies are {sorted(egress)}")
    gateway = egress["llm-gateway-egress"]
    if not matches(match_labels(gateway["spec"]["podSelector"], "llm-gateway-egress"), workloads[WORKLOAD["gateway"]]["labels"]):
        raise Failure("llm-gateway-egress does not select the gateway")
    for key, other in workloads.items():
        if key != WORKLOAD["gateway"] and matches(match_labels(gateway["spec"]["podSelector"], "x"), other["labels"]):
            raise Failure(f"llm-gateway-egress also selects {key[1]}")
    for server, port in (("database", 5432), ("cache", 6379), ("mock", 8000)):
        if not reaches(gateway, ns, own, workloads[WORKLOAD[server]]["labels"], port, ns):
            raise Failure(f"the gateway cannot reach its {server} on {port}")
    if not reaches(gateway, identity, {NAME_LABEL: identity}, {"app.kubernetes.io/name": "keycloakx"}, 8080, ns):
        raise Failure("the gateway cannot reach Keycloak's pods on 8080, where the console's sign-in asks for tokens")
    for where, labels, pods_, port in (
        (edge, {NAME_LABEL: edge}, {"app.kubernetes.io/name": "envoy", "gateway.envoyproxy.io/owning-gatewayclass": "gentian-envoy"}, 10443),
        (identity, {NAME_LABEL: identity}, {"app.kubernetes.io/name": "keycloakx"}, 9000),
        (edge, {NAME_LABEL: edge}, {"app.kubernetes.io/name": "gentian-os", "app.kubernetes.io/component": "bouncer"}, 8080),
        ("tenant-acme", {NAME_LABEL: "tenant-acme", "gentianos.io/tier": "tenant"}, {"app": "wiki"}, 8080),
        ("kernel-control", {NAME_LABEL: "kernel-control"}, {"app.kubernetes.io/name": "gentian-os"}, 8443),
        (ns, own, {"app": "something-else"}, 5432),
    ):
        if reaches(gateway, where, labels, pods_, port, ns):
            raise Failure(f"the gateway reaches {pods_} in {where} on {port}")
    if internet(gateway):
        raise Failure("without a provider the gateway may reach the internet")
    mock = egress["llm-mock-egress"]
    if mock["spec"].get("egress") or not matches(match_labels(mock["spec"]["podSelector"], "llm-mock-egress"), workloads[WORKLOAD["mock"]]["labels"]):
        raise Failure(f"the mock may call out, or the policy does not select it: {mock['spec']}")
    cache = egress["llm-cache-egress"]
    if cache["spec"].get("egress") or not matches(match_labels(cache["spec"]["podSelector"], "llm-cache-egress"), workloads[WORKLOAD["cache"]]["labels"]):
        raise Failure(f"the cache may call out, or the policy does not select it: {cache['spec']}")

    # With providers and an instance on GPUs: the gateway reaches public
    # addresses on 443 for the providers, the instances for the weights.
    docs = render(app, "-f", MODELS_CLAIM)
    egress = egress_by_name(docs)
    if set(egress) != {"llm-gateway-egress", "llm-vllm-egress", "llm-cache-egress"}:
        raise Failure(f"with GPUs and providers the egress policies are {sorted(egress)}")
    if internet(egress["llm-gateway-egress"]) != {("TCP", 443)}:
        raise Failure("with a provider the gateway does not reach public addresses on 443 alone")
    vllm = egress["llm-vllm-egress"]
    if internet(vllm) != {("TCP", 443)}:
        raise Failure("an instance does not reach public addresses on 443 alone, where its weights are downloaded from")
    instance = pods(docs)[("Deployment", "vllm-qwen-inference")]
    if not matches(match_labels(vllm["spec"]["podSelector"], "llm-vllm-egress"), instance["labels"]):
        raise Failure("llm-vllm-egress does not select the instance")
    if not reaches(egress["llm-gateway-egress"], ns, own, instance["labels"], 8000, ns):
        raise Failure("the gateway cannot reach the instance")

    # The budget Job reaches the gateway's port and nothing else.
    with tempfile.NamedTemporaryFile("w", suffix=".yaml") as f:
        f.write("spec:\n  llm:\n    enabled: true\n    personBudget:\n      maxBudget: 5\n")
        f.flush()
        docs = render(app, "-f", f.name)
    job = egress_by_name(docs).get("llm-person-budget-egress")
    if job is None:
        raise Failure("the budget Job has no egress policy")
    if not reaches(job, ns, own, pods(docs)[WORKLOAD["gateway"]]["labels"], GATEWAY_PORT, ns) or \
            reaches(job, ns, own, {"app": "llm-cache"}, 6379, ns) or internet(job):
        raise Failure("the budget Job reaches more, or other, than the gateway")


def main():
    checks = {"shape": check_shape, "clients": check_clients, "wiring": check_wiring, "off": check_off,
              "console": check_console, "vllm": check_vllm, "egress": check_egress,
              "operator": check_operator}
    args = sys.argv[1:]
    if len(args) != 1 or args[0] not in checks:
        print(f"usage: {sys.argv[0]} {'|'.join(checks)}", file=sys.stderr)
        return 2
    try:
        checks[args[0]]()
    except Failure as e:
        print(f"        {e}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
