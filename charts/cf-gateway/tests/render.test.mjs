import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { parse, parseAllDocuments } from "yaml";

const chart = join(import.meta.dirname, "..");
const credentials = ["--set", "cloudflare.accountId=account", "--set", "cloudflare.apiToken=token"];
const repository = "ghcr.io/patrickdappollonio/cf-gateway";

function helm(...args) {
  return execFileSync("helm", args, { encoding: "utf8" });
}

function render(args = [], { source = chart, release = "test", auth = credentials } = {}) {
  const output = helm("template", release, source, ...auth, ...args);
  const objects = parseAllDocuments(output, { version: "1.1" }).map(doc => {
    if (doc.errors.length) throw doc.errors[0];
    return doc.toJS();
  }).filter(Boolean);
  for (const object of objects) {
    assert.match(object.metadata?.name, /\S/, `${object.kind} must have a nonempty metadata.name`);
  }
  return objects;
}

function reject(args, messages = [], input) {
  const result = spawnSync("helm", ["template", "test", chart, ...args], { input, encoding: "utf8" });
  if (result.error) throw result.error;
  assert.ok(result.status > 0, input ?? args.join(" "));
  for (const message of messages) assert.ok(result.stderr.includes(message), result.stderr);
  return result.stderr;
}

function one(objects, kind) {
  const object = objects.find(obj => obj.kind === kind);
  assert.ok(object, `Missing ${kind}`);
  return object;
}

function podSpec(objects) {
  return one(objects, "Deployment").spec.template.spec;
}

function environment(objects) {
  return Object.fromEntries(podSpec(objects).containers[0].env.map(item => [item.name, item]));
}

test("default controller configuration", () => {
  const objects = render();
  const pod = podSpec(objects);
  const container = pod.containers[0];
  const env = environment(objects);
  assert.equal(container.image, `${repository}:0.1.0`);
  assert.equal(env.CF_API_TOKEN.valueFrom.secretKeyRef.name, one(objects, "Secret").metadata.name);
  assert.equal(env.CF_ACCOUNT_ID.value, "account");
  assert.equal(env.LOG_LEVEL.value, "info");
  assert.deepEqual(JSON.parse(env.CF_ZONES.value), {});
  assert.equal(container.livenessProbe.httpGet.path, "/healthz");
  assert.equal(container.readinessProbe.httpGet.path, "/readyz");
  assert.equal(pod.securityContext.runAsNonRoot, true);
  assert.equal(container.securityContext.allowPrivilegeEscalation, false);
  assert.equal(one(objects, "GatewayClass").spec.controllerName, "cf-gateway.dev/controller");
  assert.equal(one(objects, "Service").spec.ports[0].name, "metrics");
  assert.ok(!objects.some(obj => obj.kind === "ServiceMonitor" || obj.kind === "PodDisruptionBudget"));
});

test("existing credentials, zones and connector monitoring", () => {
  const objects = render([
    "--set", "replicaCount=2,podDisruptionBudget.enabled=true",
    "--set", "serviceMonitor.enabled=true,connectorServiceMonitor.enabled=true",
    "--set", "cloudflare.zones.example\\.com=zone-id",
    "--set", "cloudflared.podSpec.nodeSelector.pool=edge",
  ], { auth: [
    "--set", "cloudflare.accountId=account",
    "--set", "cloudflare.existingSecret.name=credentials,cloudflare.existingSecret.key=api-token",
  ] });
  assert.ok(!objects.some(obj => obj.kind === "Secret"));
  assert.equal(one(objects, "Deployment").spec.replicas, 2);
  const env = environment(objects);
  assert.deepEqual(env.CF_API_TOKEN.valueFrom.secretKeyRef, { name: "credentials", key: "api-token" });
  assert.deepEqual(JSON.parse(env.CF_ZONES.value), { "example.com": "zone-id" });
  assert.deepEqual(JSON.parse(env.CLOUDFLARED_POD_SPEC.value).nodeSelector, { pool: "edge" });
  assert.equal(one(objects, "PodDisruptionBudget").spec.minAvailable, 1);
  const monitors = objects.filter(obj => obj.kind === "ServiceMonitor");
  assert.equal(monitors.length, 2);
  const connector = monitors.find(obj => obj.metadata.name.endsWith("-connectors"));
  assert.equal(connector.spec.selector.matchLabels["app.kubernetes.io/name"], "cloudflared");
  assert.equal(connector.spec.endpoints[0].port, "metrics");
});

test("missing and conflicting credentials are rejected", () => {
  reject([]);
  reject(["--set", "cloudflare.accountId=account"]);
  reject([...credentials, "--set", "cloudflare.existingSecret.name=other"]);
});

test("packaged chart defaults to the release image and accepts a tag override", t => {
  const version = "1.2.3-rc.1";
  const destination = mkdtempSync(join(tmpdir(), "cf-gateway-"));
  t.after(() => rmSync(destination, { recursive: true }));
  helm("package", chart, "--destination", destination, "--version", version, "--app-version", version);
  const source = join(destination, `cf-gateway-${version}.tgz`);
  assert.equal(parse(helm("show", "chart", source)).home, "https://cf-gateway.dev");
  for (const [tag, args] of [[version, []], ["custom", ["--set-string", "image.tag=custom"]]]) {
    const objects = render(args, { source });
    for (const kind of ["ServiceAccount", "Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding", "GatewayClass"]) {
      one(objects, kind);
    }
    assert.equal(podSpec(objects).containers[0].image, `${repository}:${tag}`);
  }
});

test("service account must be named and cannot be default", () => {
  reject([...credentials, "--set", "serviceAccount.create=false"], ["serviceAccount.name is required"]);
  for (const values of [
    "serviceAccount.create=false,serviceAccount.name=default", "serviceAccount.name=default", "fullnameOverride=default",
  ]) {
    reject([...credentials, "--set", values], ["controller cannot use the default ServiceAccount"]);
  }
});

test("RBAC bindings reference the controller account in each namespace", () => {
  const first = render(["--namespace", "edge-a"]);
  const second = render([
    "--namespace", "true",
    "--set", "gatewayClass.name=cf-gateway-b,serviceAccount.create=false,serviceAccount.name=existing-controller",
  ]);
  for (const kind of ["ClusterRole", "ClusterRoleBinding"]) {
    assert.notEqual(one(first, kind).metadata.name, one(second, kind).metadata.name, kind);
  }
  assert.ok(!second.some(obj => obj.kind === "ServiceAccount"));
  for (const [objects, namespace, name] of [
    [first, "edge-a", one(first, "ServiceAccount").metadata.name],
    [second, "true", "existing-controller"],
  ]) {
    assert.equal(podSpec(objects).serviceAccountName, name);
    assert.equal(environment(objects).POD_NAMESPACE.valueFrom.fieldRef.fieldPath, "metadata.namespace");
    for (const kind of ["Role", "ClusterRole"]) {
      const binding = one(objects, kind + "Binding");
      assert.deepEqual(binding.roleRef, {
        apiGroup: "rbac.authorization.k8s.io", kind, name: one(objects, kind).metadata.name,
      });
      assert.deepEqual(binding.subjects, [{ kind: "ServiceAccount", name, namespace }]);
    }
  }
});

test("RBAC grants exactly the required verbs per API group and resource", () => {
  const objects = render();
  const watch = ["get", "list", "watch"];
  const write = [...watch, "create", "update", "patch"];
  const lifecycle = [...write, "delete"];
  const status = ["get", "update", "patch"];
  const events = ["create", "patch", "update"];
  const gateway = "gateway.networking.k8s.io";
  const expected = {
    Role: [
      ["", "secrets", lifecycle],
      ["", "pods", ["list", "watch"]],
      ["apps", "replicasets", ["list"]],
      ["apps", "deployments", lifecycle],
      ["policy", "poddisruptionbudgets", lifecycle],
      ["coordination.k8s.io", "leases", write],
    ],
    ClusterRole: [
      ["", "services", watch],
      ["", "configmaps", watch],
      ["", "namespaces", watch],
      ["", "events", events],
      ["events.k8s.io", "events", events],
      [gateway, "gatewayclasses", watch],
      [gateway, "gateways", [...watch, "update", "patch"]],
      [gateway, "httproutes", watch],
      [gateway, "tcproutes", watch],
      [gateway, "referencegrants", watch],
      [gateway, "backendtlspolicies", watch],
      [gateway, "backendtlspolicies/status", ["update"]],
      [gateway, "gatewayclasses/status", status],
      [gateway, "gateways/status", status],
      [gateway, "httproutes/status", status],
      [gateway, "tcproutes/status", status],
    ],
  };
  for (const [kind, grants] of Object.entries(expected)) {
    const actual = new Map();
    for (const rule of one(objects, kind).rules) {
      assert.ok(!("resourceNames" in rule));
      for (const group of rule.apiGroups) {
        for (const resource of rule.resources) {
          const key = JSON.stringify([group, resource]);
          if (!actual.has(key)) actual.set(key, new Set());
          for (const verb of rule.verbs) actual.get(key).add(verb);
        }
      }
    }
    assert.deepEqual(actual, new Map(grants.map(([group, resource, verbs]) =>
      [JSON.stringify([group, resource]), new Set(verbs)])), kind);
  }
});

test("scheduling and controller resource overrides", () => {
  const settings = {
    nodeSelector: { pool: "edge" },
    tolerations: [{ key: "dedicated", operator: "Exists", effect: "NoSchedule" }],
    affinity: {
      nodeAffinity: {
        requiredDuringSchedulingIgnoredDuringExecution: {
          nodeSelectorTerms: [{ matchExpressions: [{ key: "pool", operator: "In", values: ["edge"] }] }],
        },
      },
    },
    topologySpreadConstraints: [{
      maxSkew: 1, topologyKey: "kubernetes.io/hostname", whenUnsatisfiable: "DoNotSchedule",
      labelSelector: { matchLabels: { "app.kubernetes.io/instance": "test" } },
    }],
    priorityClassName: "edge-priority",
    terminationGracePeriodSeconds: 15,
  };
  const resources = { requests: { memory: "96Mi" }, limits: { memory: "256Mi" } };
  const args = Object.entries({ ...settings, resources }).flatMap(([key, value]) =>
    ["--set-json", `${key}=${JSON.stringify(value)}`]);
  const pod = podSpec(render(args));
  assert.deepEqual(pod.containers[0].resources, resources);
  for (const [key, value] of Object.entries(settings)) assert.deepEqual(pod[key], value, key);
});

test("scalar-like resource names remain strings", () => {
  const objects = render([
    "--set-string", "fullnameOverride=true,gatewayClass.name=null",
    "--set", "serviceMonitor.enabled=true,podDisruptionBudget.enabled=true",
  ]);
  for (const kind of ["ServiceAccount", "Role", "RoleBinding", "Deployment", "Secret", "Service",
    "ServiceMonitor", "PodDisruptionBudget"]) {
    assert.equal(one(objects, kind).metadata.name, "true", kind);
  }
  assert.equal(one(objects, "RoleBinding").roleRef.name, "true");
  assert.equal(one(objects, "GatewayClass").metadata.name, "null");
});

test("metrics selectors isolate controller and connector targets across releases", () => {
  const selectors = new Map();
  const services = new Map();
  const monitors = new Map();
  const pods = new Map();
  for (const [release, override] of [
    ["edge", ""], ["true", "cloudflared"], ["other", "custom"],
    ["a".repeat(41), ""], ["a".repeat(52) + "b", ""], ["a".repeat(52) + "c", ""],
  ]) {
    const objects = render([
      "--namespace", "shared", "--set",
      `gatewayClass.name=class-${release},nameOverride=${override},connectorServiceMonitor.enabled=true`,
      "--set", "serviceMonitor.enabled=true,podDisruptionBudget.enabled=true",
      "--set-json", 'podLabels={"app.kubernetes.io/instance":"wrong","app.kubernetes.io/name":"wrong","extra":"value"}',
    ], { release });
    const app = override || "cf-gateway";
    const name = `${release}-${app}`.slice(0, 63);
    const connector = objects.find(obj => obj.kind === "Service" && obj.metadata.name !== name).metadata.name;
    assert.ok(!services.has(connector), connector);
    assert.ok(connector.length <= 63 && connector.endsWith("-connectors"), connector);
    if (name.length <= 52) assert.equal(connector, name + "-connectors");

    const deployment = one(objects, "Deployment").spec;
    const labels = deployment.selector.matchLabels;
    if (override !== "cloudflared") {
      assert.deepEqual(labels, { "app.kubernetes.io/name": app, "app.kubernetes.io/instance": release });
    }
    pods.set(name, deployment.template.metadata.labels);
    assert.deepEqual(pods.get(name), { ...labels, extra: "value" });
    pods.set(connector, {
      "app.kubernetes.io/name": "cloudflared",
      "app.kubernetes.io/instance": environment(objects).RELEASE_NAME.value,
    });
    for (const obj of objects) {
      const target = obj.metadata.name;
      if (obj.kind === "Service") {
        services.set(target, obj.metadata.labels);
        selectors.set(target, obj.spec.selector);
      } else if (obj.kind === "ServiceMonitor") {
        monitors.set(target, obj.spec.selector.matchLabels);
      }
    }
    assert.deepEqual(one(objects, "PodDisruptionBudget").spec.selector.matchLabels, selectors.get(name));
  }

  assert.deepEqual(new Set(monitors.keys()), new Set(services.keys()));
  assert.deepEqual(new Set(services.keys()), new Set(pods.keys()));
  pods.set("unrelated", { "app.kubernetes.io/name": "cloudflared" });
  for (const [rules, targets] of [[selectors, pods], [monitors, services]]) {
    for (const [name, selector] of rules) {
      const matches = [...targets].filter(([, labels]) =>
        Object.entries(selector).every(([key, value]) => labels[key] === value));
      assert.deepEqual(matches.map(([key]) => key), [name]);
    }
  }
});

const stdinArgs = [...credentials, "-f", "-"];

test("connector replicas must be positive int32 values", () => {
  for (const count of [1, 2147483647]) {
    const objects = render(["--set-json", `cloudflared.replicas=${count}`]);
    assert.equal(environment(objects).CLOUDFLARED_REPLICAS.value, String(count));
  }
  for (const replicas of [0, -1, 1.5, 2147483648, null, "2"]) {
    reject(stdinArgs, ["cloudflared", "replicas"], JSON.stringify({ cloudflared: { replicas } }));
  }
});

const defaults = {
  postQuantum: true, edgeIPVersion: "4", region: "", gracePeriod: "30s",
  retries: 5, logLevel: "info", logOutput: "default", dnsResolverAddrs: [], tags: {},
};
const cases = JSON.parse(readFileSync(join(chart, "tests/run.json"), "utf8"));

test("connector run settings render as compact sorted JSON", () => {
  for (const overrides of [
    {}, ...cases.valid, { retries: -0 },
    {
      edgeIPVersion: "auto", region: "us", gracePeriod: "1m15s", retries: 0,
      logLevel: "warn", logOutput: "json",
      dnsResolverAddrs: ["1.1.1.1:53", "[2606:4700:4700::1111]:53"],
      tags: { site: "us-east", env: "prod" },
    },
  ]) {
    const input = Object.is(overrides.retries, -0) ? '{"retries":-0.0}' : JSON.stringify(overrides);
    const env = environment(render(["--set-json", "cloudflared.run=" + input]));
    assert.equal(env.CLOUDFLARED_PROTOCOL.value, "auto");
    const settings = { ...defaults, ...overrides };
    const expected = JSON.stringify(settings, (_, value) => {
      if (!value || typeof value !== "object" || Array.isArray(value)) return value;
      return Object.fromEntries(Object.keys(value).sort().map(key => [key, value[key]]));
    });
    assert.equal(env.CLOUDFLARED_RUN.value, expected);
  }
});

test("connector protocol and post-quantum settings", () => {
  for (const protocol of ["auto", "quic", "http2"]) {
    for (const strict of [true, false]) {
      const env = environment(render([
        "--set", `cloudflared.protocol=${protocol}`,
        "--set-json", `cloudflared.run.postQuantum=${strict}`,
      ]));
      assert.equal(env.CLOUDFLARED_PROTOCOL.value, protocol);
      assert.equal(JSON.parse(env.CLOUDFLARED_RUN.value).postQuantum, strict);
    }
  }
  reject([...credentials, "--set", "cloudflared.protocol=tcp"], ["cloudflared.protocol"]);
});

test("invalid connector run settings are rejected", () => {
  for (const run of [
    ...cases.invalid, null, [], { postQuantum: null }, { postQuantum: "false" }, { token: "secret" },
    { edgeIPVersion: 4 }, { edgeIPVersion: "5" }, { region: "eu" }, { gracePeriod: "0s" },
    { retries: -1 }, { retries: 256 }, { retries: 1.5 }, { logLevel: "trace" }, { logOutput: "file" },
    { dnsResolverAddrs: [53] }, { dnsResolverAddrs: ["$(CF_API_TOKEN):53"] },
    { tags: { env: true } }, { tags: { "bad key": "value" } }, { tags: { env: "$(CF_API_TOKEN)" } },
  ]) {
    reject(stdinArgs, ["cloudflared", "run"], JSON.stringify({ cloudflared: { run } }));
  }
});

test("connector run settings allow 120 KiB and reject one byte more without echoing the tag", () => {
  const overhead = Buffer.byteLength(JSON.stringify({ ...defaults, tags: { env: "" } }));
  const tag = "a".repeat(120 * 1024 - overhead);
  const input = env => JSON.stringify({ cloudflared: { run: { tags: { env } } } });
  execFileSync("helm", ["template", "test", chart, ...stdinArgs], { input: input(tag) });
  const stderr = reject(stdinArgs, ["cloudflared.run", "120 KiB"], input(tag + "a"));
  assert.ok(!stderr.includes(tag + "a"));
});

test("operator verbosity is independent of connector verbosity", () => {
  assert.equal(environment(render(["--set", "logLevel=null"])).LOG_LEVEL.value, "info");
  const env = environment(render(["--set", "logLevel=debug,cloudflared.run.logLevel=warn"]));
  assert.equal(env.LOG_LEVEL.value, "debug");
  assert.equal(JSON.parse(env.CLOUDFLARED_RUN.value).logLevel, "warn");
  reject([...credentials, "--set", "logLevel=fatal"], ["logLevel"]);
});
