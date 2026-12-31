"""Offline checks against the bundled Blueprint and local copies of its pinned charts."""

import json
import os
import re
import subprocess
import tempfile
import unittest
from itertools import product
from pathlib import Path

OPERATOR = Path(__file__).resolve().parents[1]
ANNOTATION = "ai-factory.suse.com/telemetry"
ENDPOINT = "gateway.observability.svc:4317"
NAMESPACE = "apps"


def run(*args, stdin=None):
    # Keep helm template independent of the caller's cluster and registry settings.
    with tempfile.TemporaryDirectory() as home:
        return subprocess.run(
            args,
            input=stdin,
            text=True,
            check=True,
            stdout=subprocess.PIPE,
            env={"HOME": home, "KUBECONFIG": os.devnull, "PATH": os.environ["PATH"]},
        ).stdout


def read_yaml(text, expression="."):
    return json.loads(run("yq", "ea", "-o=json", "-I=0", expression, "-", stdin=text))


def render(chart_env, component, override):
    name = component["chartName"]
    chart = Path(os.environ[chart_env]).resolve(strict=True)
    metadata = read_yaml(run("helm", "show", "chart", chart))
    if (metadata["name"], metadata["version"]) != (name, component["chartVersion"]):
        raise ValueError(
            f"Expected the pinned {name} chart {component['chartVersion']}"
        )

    values = component["values"]
    with tempfile.TemporaryDirectory() as tmp:
        patch = Path(tmp) / "override.json"
        patch.write_text(json.dumps(override))
        command = [
            "helm",
            "template",
            name,
            chart,
            "-n",
            NAMESPACE,
            "-f",
            "-",
            "-f",
            patch,
        ]
        manifests = run(*command, stdin=json.dumps(values))
    return read_yaml(
        manifests,
        '[select(.kind == "Deployment" or .kind == "ServiceMonitor" or '
        '.kind == "Service" or .kind == "ConfigMap")]',
    )


def objects(manifests, kind):
    return [item for item in manifests if item["kind"] == kind]


class InferenceTelemetry(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        template = "templates/default-blueprints.yaml"
        bundled = run("helm", "template", "factory", OPERATOR, "--show-only", template)
        bp = read_yaml(
            bundled, 'select(.metadata.name == "suse-inference-endpoint-1-1-0")'
        )
        cls.contract = json.loads(bp["metadata"]["annotations"][ANNOTATION])
        cls.components = {c["chartName"]: c for c in bp["spec"]["components"]}

    def test_contract_only_changes_managed_settings(self):
        self.assertEqual(set(self.contract), {"version", "metrics", "traces"})
        self.assertEqual(self.contract["version"], 1)
        self.assertEqual(set(self.components), {"vllm-stack", "litellm"})
        self.assertEqual(
            self.contract["metrics"],
            {
                "vllm-stack": {"aifTelemetry": {"metrics": True}},
                "litellm": {
                    "proxy_config": {
                        "litellm_settings": {
                            "callbacks": ["detect_prompt_injection", "prometheus"],
                            "require_auth_for_metrics_endpoint": True,
                            "prometheus_metrics_config": [
                                {
                                    "group": "inference",
                                    "metrics": [
                                        "litellm_deployment_total_requests",
                                        "litellm_deployment_failure_responses",
                                        "litellm_input_tokens_metric",
                                        "litellm_output_tokens_metric",
                                        "litellm_request_total_latency_metric",
                                    ],
                                    "include_labels": ["requested_model"],
                                },
                                {
                                    "group": "requests",
                                    "metrics": ["litellm_proxy_total_requests_metric"],
                                    "include_labels": ["requested_model", "status_code"],
                                },
                                {
                                    "group": "volume",
                                    "metrics": [
                                        "litellm_proxy_failed_requests_metric",
                                        "litellm_total_tokens_metric",
                                        "litellm_spend_metric",
                                    ],
                                    "include_labels": ["requested_model"],
                                },
                            ],
                        }
                    }
                },
            },
        )
        self.assertEqual(
            self.contract["traces"],
            {
                "vllm-stack": {"routerSpec": {"otel": {"endpoint": "${OTLP_GRPC_ENDPOINT}"}}},
            },
        )

    @unittest.skipUnless(os.getenv("VLLM_CHART"), "supply local VLLM_CHART")
    def test_independent_signals(self):
        for metrics, traces in product((False, True), repeat=2):
            with self.subTest(metrics=metrics, traces=traces):
                patch = {}
                if metrics:
                    patch.update(self.contract["metrics"]["vllm-stack"])
                if traces:
                    trace = json.dumps(self.contract["traces"]["vllm-stack"])
                    patch.update(
                        json.loads(trace.replace("${OTLP_GRPC_ENDPOINT}", ENDPOINT))
                    )
                docs = render("VLLM_CHART", self.components["vllm-stack"], patch)
                self.check_router(objects(docs, "Deployment"), traces)
                (router,) = [
                    svc for svc in objects(docs, "Service")
                    if svc["metadata"]["name"] == "vllm-stack-router-service"
                ]
                self.assertEqual(router["spec"]["type"], "ClusterIP")
                self.assertIn(
                    (80, 8000),
                    [(p["port"], p["targetPort"]) for p in router["spec"]["ports"]],
                )
                monitors = objects(docs, "ServiceMonitor")
                self.assertEqual(len(monitors), 2 if metrics else 0)
                if metrics:
                    self.check_monitors(monitors, objects(docs, "Service"))

    def check_router(self, deployments, traces):
        roles = [
            d["metadata"]["labels"]["app.kubernetes.io/component"] for d in deployments
        ]
        self.assertCountEqual(roles, ["router", "serving-engine"])
        for role, deployment in zip(roles, deployments):
            container = deployment["spec"]["template"]["spec"]["containers"][0]
            args = container.get("args", [])
            labels = deployment["spec"]["template"]["metadata"]["labels"]
            self.assertEqual(
                labels.get("suse.ai.product"), "vllm" if role == "serving-engine" else None
            )
            flags = [a for a in args if a.startswith("--otel-")]
            if traces and role == "router":
                self.assertCountEqual(flags, ["--otel-endpoint", "--otel-service-name"])
                self.assertEqual(args[args.index("--otel-endpoint") + 1], ENDPOINT)
                self.assertEqual(
                    args[args.index("--otel-service-name") + 1], "vllm-router"
                )
            else:
                self.assertEqual(flags, [])

    def check_monitors(self, monitors, services):
        endpoints = {}
        for monitor in monitors:
            meta, spec = monitor["metadata"], monitor["spec"]
            self.assertEqual(meta["namespace"], NAMESPACE)
            self.assertEqual(meta["labels"]["observability.suse.com/agent"], "scrape")
            self.assertNotIn("namespaceSelector", spec)
            (endpoint,) = spec["endpoints"]
            self.assertEqual(endpoint["interval"], "15s")
            labels = spec["selector"]["matchLabels"]
            targets = {
                r["targetLabel"]: r
                for r in endpoint["relabelings"]
                if "targetLabel" in r
            }
            self.assertEqual(
                targets["instance"]["sourceLabels"], ["__meta_kubernetes_pod_uid"]
            )
            self.assertEqual(
                targets["job"]["sourceLabels"], ["__meta_kubernetes_service_name"]
            )
            product_name = targets["suse_ai_product"]["replacement"]
            self.assertEqual(
                meta["name"],
                "vllm-stack-aif-" + ("engines" if product_name == "vllm" else "litellm"),
            )
            endpoints[product_name] = endpoint
            selected = [
                s for s in services if labels.items() <= s["metadata"]["labels"].items()
            ]
            if product_name == "vllm":
                self.assertEqual(labels["app.kubernetes.io/instance"], "vllm-stack")
                self.assertEqual(
                    labels["app.kubernetes.io/component"], "serving-engine"
                )
                (svc,) = selected
                self.assertTrue(svc["metadata"]["name"].endswith("-engine-service"))
                (port,) = [
                    p for p in svc["spec"]["ports"] if p["name"] == endpoint["port"]
                ]
                self.assertEqual(
                    (port["port"], port["targetPort"]), (80, "container-port")
                )
                self.assertNotIn("authorization", endpoint)
            else:
                self.assertEqual(selected, [])
                self.check_proxy_monitor(endpoint, labels)

        for name, path, metric in (
            ("vllm", "/metrics", "vllm:time_to_first_token_seconds_bucket"),
            ("litellm", "/metrics/", "litellm_deployment_total_requests_total"),
        ):
            self.assertEqual(endpoints[name]["path"], path)
            (rule,) = endpoints[name]["metricRelabelings"]
            self.assertEqual(
                (rule["action"], rule["sourceLabels"]), ("keep", ["__name__"])
            )
            self.assertTrue(re.fullmatch(rule["regex"], metric))
            self.assertFalse(re.fullmatch(rule["regex"], "unexpected_payload"))
            if name == "litellm":
                for metric_name in (
                    "litellm_output_tokens_metric_total",
                    "litellm_deployment_failure_responses_total",
                    "litellm_request_total_latency_metric",
                    "litellm_request_total_latency_metric_bucket",
                ):
                    self.assertTrue(re.fullmatch(rule["regex"], metric_name))
                for family in (
                    "litellm_proxy_total_requests_metric",
                    "litellm_proxy_failed_requests_metric",
                    "litellm_total_tokens_metric",
                    "litellm_spend_metric",
                ):
                    for suffix in ("", "_total"):
                        self.assertRegex(family + suffix, "^" + rule["regex"] + "$")
                for unwanted in (
                    "litellm_proxy_total_requests_metric_created",
                    "litellm_remaining_budget_metric",
                    "litellm_tokens_metric_total",
                    "litellm_input_cached_tokens_metric_total",
                ):
                    self.assertIsNone(re.fullmatch(rule["regex"], unwanted))

    def check_proxy_monitor(self, endpoint, labels):
        self.assertEqual(
            labels,
            {
                "app.kubernetes.io/instance": "litellm",
                "app.kubernetes.io/name": "litellm",
            },
        )
        self.assertEqual(endpoint["port"], "http")
        service_filter = {
            "sourceLabels": ["__meta_kubernetes_service_name"],
            "action": "keep",
            "regex": "litellm",
        }
        self.assertIn(service_filter, endpoint["relabelings"])
        self.assertIs(endpoint["followRedirects"], False)
        ref = {"name": "litellm-metrics", "key": "key"}
        self.assertEqual(
            endpoint["authorization"], {"type": "Bearer", "credentials": ref}
        )

    @unittest.skipUnless(os.getenv("LITELLM_CHART"), "supply local LITELLM_CHART")
    def test_pinned_litellm_service_and_callbacks(self):
        for enabled in (False, True):
            patch = self.contract["metrics"]["litellm"] if enabled else {}
            docs = render("LITELLM_CHART", self.components["litellm"], patch)
            (proxy_deploy,) = [
                d for d in objects(docs, "Deployment") if d["metadata"]["name"] == "litellm"
            ]
            self.assertEqual(
                proxy_deploy["spec"]["template"]["metadata"]["labels"]["suse.ai.product"],
                "litellm",
            )
            self.assertEqual(objects(docs, "ServiceMonitor"), [])
            (svc,) = [
                s
                for s in objects(docs, "Service")
                if s["metadata"]["name"] == "litellm"
            ]
            for key in ("app.kubernetes.io/name", "app.kubernetes.io/instance"):
                self.assertEqual(svc["metadata"]["labels"][key], "litellm")
            self.assertIn(
                ("http", 4000), [(p["name"], p["port"]) for p in svc["spec"]["ports"]]
            )
            (config,) = [
                c["data"]["config.yaml"]
                for c in objects(docs, "ConfigMap")
                if "config.yaml" in c.get("data", {})
            ]
            proxy = read_yaml(config)
            self.assertEqual(
                proxy["model_list"][0]["litellm_params"]["api_base"],
                "http://vllm-stack-router-service:80/v1",
            )
            settings = proxy["litellm_settings"]
            expected = ["detect_prompt_injection"] + (["prometheus"] if enabled else [])
            self.assertEqual(settings["callbacks"], expected)
            if enabled:
                self.assertIs(settings["require_auth_for_metrics_endpoint"], True)
                profile = self.contract["metrics"]["litellm"]["proxy_config"][
                    "litellm_settings"
                ]
                self.assertEqual(
                    settings["prometheus_metrics_config"],
                    profile["prometheus_metrics_config"],
                )
            else:
                self.assertNotIn("prometheus_metrics_config", settings)


if __name__ == "__main__":
    unittest.main(verbosity=2)
