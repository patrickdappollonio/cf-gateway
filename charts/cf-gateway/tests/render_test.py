#!/usr/bin/env python3
import json
import subprocess
import tempfile
from pathlib import Path

import yaml

CHART = Path(__file__).resolve().parents[1]
CREDENTIALS = ("--set", "cloudflare.accountId=account", "--set", "cloudflare.apiToken=token")


def render(*values, chart=CHART, release="test"):
    result = subprocess.run(["helm", "template", release, str(chart), *values], text=True, capture_output=True, check=True)
    return [obj for obj in yaml.safe_load_all(result.stdout) if obj]


def one(objects, kind):
    return next(obj for obj in objects if obj["kind"] == kind)


def test_release_image_tag():
    version = "1.2.3-rc.1"
    repository = "ghcr.io/patrickdappollonio/cf-gateway"
    with tempfile.TemporaryDirectory() as destination:
        subprocess.run(
            ["helm", "package", str(CHART), "--destination", destination, "--version", version, "--app-version", version],
            text=True, capture_output=True, check=True,
        )
        package = Path(destination) / f"cf-gateway-{version}.tgz"
        metadata = subprocess.run(
            ["helm", "show", "chart", str(package)], text=True, capture_output=True, check=True,
        )
        assert yaml.safe_load(metadata.stdout)["home"] == "https://cf-gateway.dev"
        for expected, overrides in ((version, ()), ("custom", ("--set-string", "image.tag=custom"))):
            objects = render(*CREDENTIALS, *overrides, chart=package)
            assert {"ServiceAccount", "Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding", "GatewayClass"} <= {
                obj["kind"] for obj in objects
            }
            deployment = one(objects, "Deployment")
            controller = deployment["spec"]["template"]["spec"]["containers"][0]
            assert controller["image"] == f"{repository}:{expected}", controller["image"]


def test_service_account_validation():
    for overrides, message in (
        (("serviceAccount.create=false",), "serviceAccount.name is required"),
        (("serviceAccount.create=false", "serviceAccount.name=default"), "controller cannot use the default ServiceAccount"),
        (("serviceAccount.name=default",), "controller cannot use the default ServiceAccount"),
        (("fullnameOverride=default",), "controller cannot use the default ServiceAccount"),
    ):
        result = subprocess.run(
            ["helm", "template", "test", str(CHART), *CREDENTIALS, "--set", ",".join(overrides)],
            capture_output=True, text=True,
        )
        assert result.returncode != 0, overrides
        assert message in result.stderr, result.stderr


def test_rbac_bindings():
    first = render(*CREDENTIALS, "--namespace", "edge-a")
    second = render(
        *CREDENTIALS, "--namespace", "true",
        "--set", "gatewayClass.name=cf-gateway-b,serviceAccount.create=false,serviceAccount.name=existing-controller",
    )
    for kind in ("ClusterRole", "ClusterRoleBinding"):
        assert one(first, kind)["metadata"]["name"] != one(second, kind)["metadata"]["name"], kind

    account = one(first, "ServiceAccount")["metadata"]["name"]
    assert not any(obj["kind"] == "ServiceAccount" for obj in second)
    for objects, namespace, account_name in (
        (first, "edge-a", account),
        (second, "true", "existing-controller"),
    ):
        pod = one(objects, "Deployment")["spec"]["template"]["spec"]
        assert pod["serviceAccountName"] == account_name
        env = {item["name"]: item for item in pod["containers"][0]["env"]}
        assert env["POD_NAMESPACE"]["valueFrom"]["fieldRef"]["fieldPath"] == "metadata.namespace"
        for role_kind in ("Role", "ClusterRole"):
            role = one(objects, role_kind)
            binding = one(objects, role_kind + "Binding")
            assert binding["roleRef"] == {
                "apiGroup": "rbac.authorization.k8s.io",
                "kind": role_kind,
                "name": role["metadata"]["name"],
            }
            assert binding["subjects"] == [
                {"kind": "ServiceAccount", "name": account_name, "namespace": namespace}
            ]


def test_rbac_permissions():
    objects = render(*CREDENTIALS)
    lifecycle = {"get", "list", "watch", "create", "update", "patch", "delete"}
    watch = {"get", "list", "watch"}
    status = {"get", "update", "patch"}
    events = {"create", "patch", "update"}
    expected = {
        "Role": {
            ("", "secrets"): lifecycle,
            ("", "pods"): {"list", "watch"},
            ("apps", "replicasets"): {"list"},
            ("apps", "deployments"): lifecycle,
            ("policy", "poddisruptionbudgets"): lifecycle,
            ("coordination.k8s.io", "leases"): lifecycle - {"delete"},
        },
        "ClusterRole": {
            ("", "services"): watch,
            ("", "configmaps"): watch,
            ("", "namespaces"): watch,
            ("", "events"): events,
            ("events.k8s.io", "events"): events,
            ("gateway.networking.k8s.io", "gatewayclasses"): watch,
            ("gateway.networking.k8s.io", "gateways"): watch | {"update", "patch"},
            ("gateway.networking.k8s.io", "httproutes"): watch,
            ("gateway.networking.k8s.io", "tcproutes"): watch,
            ("gateway.networking.k8s.io", "referencegrants"): watch,
            ("gateway.networking.k8s.io", "backendtlspolicies"): watch,
            ("gateway.networking.k8s.io", "backendtlspolicies/status"): {"update"},
            ("gateway.networking.k8s.io", "gatewayclasses/status"): status,
            ("gateway.networking.k8s.io", "gateways/status"): status,
            ("gateway.networking.k8s.io", "httproutes/status"): status,
            ("gateway.networking.k8s.io", "tcproutes/status"): status,
        },
    }
    for kind, expected_grants in expected.items():
        grants = {}
        for rule in one(objects, kind)["rules"]:
            assert "resourceNames" not in rule
            for group in rule["apiGroups"]:
                for resource in rule["resources"]:
                    grants.setdefault((group, resource), set()).update(rule["verbs"])
        assert grants == expected_grants, f"{kind} rendered grants differ from expected: {grants}"


def test_scheduling():
    settings = {
        "nodeSelector": {"pool": "edge"},
        "tolerations": [{"key": "dedicated", "operator": "Exists", "effect": "NoSchedule"}],
        "affinity": {
            "nodeAffinity": {
                "requiredDuringSchedulingIgnoredDuringExecution": {
                    "nodeSelectorTerms": [
                        {"matchExpressions": [{"key": "pool", "operator": "In", "values": ["edge"]}]}
                    ]
                }
            }
        },
        "topologySpreadConstraints": [{
            "maxSkew": 1,
            "topologyKey": "kubernetes.io/hostname",
            "whenUnsatisfiable": "DoNotSchedule",
            "labelSelector": {"matchLabels": {"app.kubernetes.io/instance": "test"}},
        }],
        "priorityClassName": "edge-priority",
        "terminationGracePeriodSeconds": 15,
    }
    overrides = tuple(arg for key, value in settings.items() for arg in ("--set-json", f"{key}={json.dumps(value)}"))
    resources = {"requests": {"memory": "96Mi"}, "limits": {"memory": "256Mi"}}
    objects = render(*CREDENTIALS, *overrides, "--set-json", f"resources={json.dumps(resources)}")
    pod = one(objects, "Deployment")["spec"]["template"]["spec"]
    assert pod["containers"][0]["resources"] == resources
    for key, value in settings.items():
        assert pod[key] == value, key


def test_scalar_names():
    objects = render(
        *CREDENTIALS, "--set-string", "fullnameOverride=true,gatewayClass.name=null",
        "--set", "serviceMonitor.enabled=true,podDisruptionBudget.enabled=true",
    )
    for kind in ("ServiceAccount", "Role", "RoleBinding", "Deployment", "Secret", "Service",
                 "ServiceMonitor", "PodDisruptionBudget"):
        assert one(objects, kind)["metadata"]["name"] == "true", kind
    assert one(objects, "RoleBinding")["roleRef"]["name"] == "true"
    assert one(objects, "GatewayClass")["metadata"]["name"] == "null"


def test_connector_metrics():
    selectors = {}
    services = {}
    monitors = {}
    pods = {}
    for release, override in (
        ("edge", ""), ("true", "cloudflared"), ("other", "custom"),
        ("a" * 41, ""), ("a" * 52 + "b", ""), ("a" * 52 + "c", ""),
    ):
        objects = render(
            *CREDENTIALS, "--namespace", "shared", "--set",
            f"gatewayClass.name=class-{release},nameOverride={override},connectorServiceMonitor.enabled=true",
            "--set", "serviceMonitor.enabled=true,podDisruptionBudget.enabled=true",
            "--set-json", 'podLabels={"app.kubernetes.io/instance":"wrong","app.kubernetes.io/name":"wrong","extra":"value"}',
            release=release,
        )
        name = f"{release}-{override or 'cf-gateway'}"[:63]
        connector = next(o["metadata"]["name"] for o in objects
                         if o["kind"] == "Service" and o["metadata"]["name"] != name)
        assert connector not in services, connector
        assert len(connector) <= 63 and connector.endswith("-connectors"), connector
        if len(name) <= 52:
            assert connector == f"{name}-connectors"
        deployment = one(objects, "Deployment")["spec"]
        template = deployment["template"]
        pods[name] = template["metadata"]["labels"]
        labels = deployment["selector"]["matchLabels"]
        if override != "cloudflared":
            assert labels == {"app.kubernetes.io/name": override or "cf-gateway", "app.kubernetes.io/instance": release}
        assert pods[name] == {**labels, "extra": "value"}
        env = {item["name"]: item for item in template["spec"]["containers"][0]["env"]}
        pods[connector] = {"app.kubernetes.io/name": "cloudflared", "app.kubernetes.io/instance": env["RELEASE_NAME"]["value"]}
        for obj in objects:
            target = obj["metadata"]["name"]
            if obj["kind"] == "Service":
                services[target] = obj["metadata"]["labels"]
                selectors[target] = obj["spec"]["selector"]
            elif obj["kind"] == "ServiceMonitor":
                monitors[target] = obj["spec"]["selector"]["matchLabels"]
        assert one(objects, "PodDisruptionBudget")["spec"]["selector"]["matchLabels"] == selectors[name]

    assert monitors.keys() == services.keys() == pods.keys()
    pods["unrelated"] = {"app.kubernetes.io/name": "cloudflared"}
    for rules, targets in ((selectors, pods), (monitors, services)):
        for name, selector in rules.items():
            matches = [key for key, labels in targets.items() if selector.items() <= labels.items()]
            assert matches == [name], (name, matches)


def test_connector_replicas():
    for count in (1, 2147483647):
        objects = render(*CREDENTIALS, "--set-json", f"cloudflared.replicas={count}")
        container = one(objects, "Deployment")["spec"]["template"]["spec"]["containers"][0]
        env = {item["name"]: item for item in container["env"]}
        assert env["CLOUDFLARED_REPLICAS"]["value"] == str(count), env["CLOUDFLARED_REPLICAS"]

    for invalid in (0, -1, 1.5, 2147483648, None, "2"):
        result = subprocess.run(
            ["helm", "template", "test", str(CHART), *CREDENTIALS, "-f", "-"],
            input=json.dumps({"cloudflared": {"replicas": invalid}}), capture_output=True, text=True,
        )
        assert result.returncode != 0, invalid
        assert "cloudflared" in result.stderr and "replicas" in result.stderr, result.stderr


def test_connector_run():
    defaults = {
        "postQuantum": True, "edgeIPVersion": "4", "region": "", "gracePeriod": "30s",
        "retries": 5, "logLevel": "info", "logOutput": "default", "dnsResolverAddrs": [], "tags": {},
    }
    cases = json.loads((CHART / "tests/run.json").read_text())
    for overrides in (
        {}, *cases["valid"], {"retries": -0.0},
        {
            "edgeIPVersion": "auto", "region": "us", "gracePeriod": "1m15s", "retries": 0,
            "logLevel": "warn", "logOutput": "json",
            "dnsResolverAddrs": ["1.1.1.1:53", "[2606:4700:4700::1111]:53"],
            "tags": {"site": "us-east", "env": "prod"},
        },
    ):
        objects = render(*CREDENTIALS, "--set-json", "cloudflared.run=" + json.dumps(overrides))
        container = one(objects, "Deployment")["spec"]["template"]["spec"]["containers"][0]
        env = {item["name"]: item for item in container["env"]}
        assert env["CLOUDFLARED_PROTOCOL"]["value"] == "auto"
        settings = {**defaults, **overrides}
        settings["retries"] = int(settings["retries"])
        expected = json.dumps(settings, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
        assert env["CLOUDFLARED_RUN"]["value"] == expected, env["CLOUDFLARED_RUN"]

    for protocol in ("auto", "quic", "http2"):
        for strict in (True, False):
            objects = render(*CREDENTIALS, "--set", f"cloudflared.protocol={protocol}",
                             "--set-json", f"cloudflared.run.postQuantum={json.dumps(strict)}")
            container = one(objects, "Deployment")["spec"]["template"]["spec"]["containers"][0]
            env = {item["name"]: item for item in container["env"]}
            assert env["CLOUDFLARED_PROTOCOL"]["value"] == protocol
            assert json.loads(env["CLOUDFLARED_RUN"]["value"])["postQuantum"] is strict

    result = subprocess.run(["helm", "template", "test", str(CHART), *CREDENTIALS, "--set", "cloudflared.protocol=tcp"],
                            capture_output=True, text=True)
    assert result.returncode != 0 and "cloudflared.protocol" in result.stderr

    for invalid in (
        *cases["invalid"], None, [], {"postQuantum": None}, {"postQuantum": "false"}, {"token": "secret"},
        {"edgeIPVersion": 4}, {"edgeIPVersion": "5"}, {"region": "eu"}, {"gracePeriod": "0s"},
        {"retries": -1}, {"retries": 256}, {"retries": 1.5}, {"logLevel": "trace"}, {"logOutput": "file"},
        {"dnsResolverAddrs": [53]}, {"dnsResolverAddrs": ["$(CF_API_TOKEN):53"]},
        {"tags": {"env": True}}, {"tags": {"bad key": "value"}}, {"tags": {"env": "$(CF_API_TOKEN)"}},
    ):
        result = subprocess.run(
            ["helm", "template", "test", str(CHART), *CREDENTIALS, "-f", "-"],
            input=json.dumps({"cloudflared": {"run": invalid}}), capture_output=True, text=True,
        )
        assert result.returncode != 0, invalid
        assert "cloudflared" in result.stderr and "run" in result.stderr, result.stderr

    overhead = len(json.dumps({**defaults, "tags": {"env": ""}}, separators=(",", ":")))
    for extra in (0, 1):
        tag = "a" * (120 * 1024 - overhead + extra)
        result = subprocess.run(
            ["helm", "template", "test", str(CHART), *CREDENTIALS, "-f", "-"],
            input=json.dumps({"cloudflared": {"run": {"tags": {"env": tag}}}}), capture_output=True, text=True,
        )
        if extra:
            assert result.returncode != 0 and "cloudflared.run" in result.stderr and "120 KiB" in result.stderr
            assert tag not in result.stderr
        else:
            assert result.returncode == 0, result.stderr


def main():
    test_connector_replicas()
    test_connector_run()
    test_scalar_names()
    test_connector_metrics()
    objects = render("--set", "cloudflare.accountId=account", "--set", "cloudflare.apiToken=token")
    deployment = one(objects, "Deployment")
    pod = deployment["spec"]["template"]["spec"]
    container = pod["containers"][0]
    env = {item["name"]: item for item in container["env"]}
    assert container["image"] == "ghcr.io/patrickdappollonio/cf-gateway:0.1.0"
    assert env["CF_API_TOKEN"]["valueFrom"]["secretKeyRef"]["name"] == one(objects, "Secret")["metadata"]["name"]
    assert env["CF_ACCOUNT_ID"]["value"] == "account"
    assert json.loads(env["CF_ZONES"]["value"]) == {}
    assert container["livenessProbe"]["httpGet"]["path"] == "/healthz"
    assert container["readinessProbe"]["httpGet"]["path"] == "/readyz"
    assert pod["securityContext"]["runAsNonRoot"] is True
    assert container["securityContext"]["allowPrivilegeEscalation"] is False
    assert one(objects, "GatewayClass")["spec"]["controllerName"] == "cf-gateway.dev/controller"
    assert one(objects, "Service")["spec"]["ports"][0]["name"] == "metrics"
    assert not any(o["kind"] == "ServiceMonitor" for o in objects)
    assert not any(o["kind"] == "PodDisruptionBudget" for o in objects)

    objects = render("--set", "cloudflare.accountId=account", "--set", "cloudflare.existingSecret.name=credentials", "--set", "cloudflare.existingSecret.key=api-token", "--set", "replicaCount=2", "--set", "podDisruptionBudget.enabled=true", "--set", "serviceMonitor.enabled=true", "--set", "connectorServiceMonitor.enabled=true", "--set", "cloudflare.zones.example\\.com=zone-id", "--set", "cloudflared.podSpec.nodeSelector.pool=edge")
    assert not any(o["kind"] == "Secret" for o in objects)
    deployment = one(objects, "Deployment")
    assert deployment["spec"]["replicas"] == 2
    env = {item["name"]: item for item in deployment["spec"]["template"]["spec"]["containers"][0]["env"]}
    assert env["CF_API_TOKEN"]["valueFrom"]["secretKeyRef"] == {"name": "credentials", "key": "api-token"}
    assert json.loads(env["CF_ZONES"]["value"]) == {"example.com": "zone-id"}
    assert json.loads(env["CLOUDFLARED_POD_SPEC"]["value"])["nodeSelector"] == {"pool": "edge"}
    assert one(objects, "PodDisruptionBudget")["spec"]["minAvailable"] == 1
    monitors = [o for o in objects if o["kind"] == "ServiceMonitor"]
    assert len(monitors) == 2
    connector = next(o for o in monitors if o["metadata"]["name"].endswith("-connectors"))
    assert connector["spec"]["selector"]["matchLabels"]["app.kubernetes.io/name"] == "cloudflared"
    assert connector["spec"]["endpoints"][0]["port"] == "metrics"

    for args in ([], ["--set", "cloudflare.accountId=account"], ["--set", "cloudflare.accountId=account", "--set", "cloudflare.apiToken=token", "--set", "cloudflare.existingSecret.name=other"]):
        result = subprocess.run(["helm", "template", "test", str(CHART), *args], capture_output=True, text=True)
        assert result.returncode != 0, args
    test_service_account_validation()
    test_rbac_bindings()
    test_rbac_permissions()
    test_scheduling()
    test_release_image_tag()
    print("render tests passed")


if __name__ == "__main__":
    main()
