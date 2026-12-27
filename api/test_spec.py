"""Regression checks for the published OpenAPI document (requires PyYAML)."""

import re
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path
from urllib.parse import urlparse

import yaml


def load_spec():
    return yaml.load(
        Path(__file__).with_name("bringyour.yml").read_text(),
        Loader=getattr(yaml, "CSafeLoader", yaml.SafeLoader),
    )


class SpecTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.spec = load_spec()

    def test_compute_listing_distinguishes_public_prices_from_authenticated_choices(self):
        read = self.spec["paths"]["/compute/tiers"]["get"]
        self.assertEqual("computeTiers", read["operationId"])
        self.assertNotIn("x-internal", read)
        self.assertEqual([{}, {"BearerAuth": []}], read["security"])
        self.assertNotIn("requestBody", read)
        response = read["responses"]["200"]
        self.assertEqual({"Cache-Control", "Vary"}, set(response["headers"]))
        listing = response["content"]["application/json"]["schema"]["$ref"]
        self.assertEqual("#/components/schemas/ComputeTierListing", listing)
        schemas = self.spec["components"]["schemas"]
        tiers = schemas["ComputeTierListing"]
        self.assertEqual({"plans", "price_list"}, set(tiers["required"]))
        fields = tiers["properties"]
        self.assertEqual(
            {"plans", "price_list", "network_plan", "sales_open", "credit_open", "not_for_sale", "storage_stays", "may_buy",
             "buys_signed_in", "period", "paygo", "other_plan", "requests"},
            set(fields),
        )
        other = fields["other_plan"]
        self.assertEqual({"tier", "market", "renewal", "end_ms"}, set(other["properties"]))
        self.assertEqual(set(other["properties"]), set(other["required"]))
        self.assertEqual(["on", "stopping", "off"], other["properties"]["renewal"]["enum"])
        self.assertEqual("#/components/schemas/ComputePaygoStatus", fields["paygo"]["$ref"])
        self.assertEqual((6, 6), (fields["plans"]["minItems"], fields["plans"]["maxItems"]))
        self.assertEqual(
            ["community", "network_pro", "mini", "pro", "ultra", "team"],
            schemas["ComputePlan"]["properties"]["plan"]["enum"],
        )
        prices = schemas["ComputePlanPrices"]
        self.assertNotIn("enclave_offers", prices["required"])
        self.assertIn("month_nano_usd", schemas["ComputePriceListEnclave"]["properties"])
        self.assertIn("reserve_nano_usd", schemas["ComputeVerifiedEnclaveOffer"]["required"])
        self.assertNotIn("reserve_nano_usd", schemas["ComputePriceListEnclave"]["properties"])

    def test_compute_plan_request_and_device_invoice_never_take_an_identity_or_payment(self):
        paths = self.spec["paths"]
        schemas = self.spec["components"]["schemas"]
        request = paths["/compute/request"]["post"]
        invoice = paths["/compute/credits/crypto"]["post"]
        self.assertEqual("computeRequest", request["operationId"])
        self.assertNotIn("x-internal", request)
        self.assertEqual("computeCreditsCrypto", invoice["operationId"])
        self.assertTrue(invoice["x-internal"])
        for operation, fields in [(request, {"action"}), (invoice, {"asset", "quantity"})]:
            self.assertEqual([{"BearerAuth": []}], operation["security"])
            self.assertTrue(operation["requestBody"]["required"])
            body = operation["requestBody"]["content"]["application/json"]["schema"]
            self.assertFalse(body["additionalProperties"])
            self.assertEqual(fields, set(body["required"]))
            self.assertEqual(fields, set(body["properties"]))
            self.assertNotIn("parameters", operation)
        self.assertEqual(["model", "enclave", "search", "storage"], schemas["ComputeRequestAction"]["enum"])
        self.assertEqual(["usdc_solana", "zec", "xmr", "tao", "btc", "eth", "sol"], schemas["ComputeInvoiceAsset"]["enum"])
        count = schemas["ComputeInvoiceStepCount"]
        self.assertEqual((1, 20), (count["minimum"], count["maximum"]))
        result = invoice["responses"]["200"]["content"]["application/json"]["schema"]["$ref"]
        self.assertEqual("#/components/schemas/ComputeDeviceInvoice", result)
        display = schemas["ComputeDeviceInvoice"]
        self.assertFalse(display["additionalProperties"])
        self.assertEqual(
            {"intent_id", "asset", "quantity", "network", "network_warning", "amount",
             "address", "memo", "uri", "expires_at"},
            set(display["properties"]),
        )
        self.assertEqual({"memo", "uri"}, set(display["properties"]) - set(display["required"]))

    def test_paygo_reads_usage_and_limits_setup_to_the_signed_in_web_page(self):
        paths = self.spec["paths"]
        self.assertNotIn("/compute/auto-renew", paths)
        read = paths["/compute/paygo"]["get"]
        change = paths["/compute/paygo"]["post"]
        self.assertEqual("computePaygo", read["operationId"])
        self.assertNotIn("requestBody", read)
        self.assertFalse(read.get("x-internal", False))
        self.assertEqual("computeSetPaygo", change["operationId"])
        self.assertTrue(change["x-internal"])
        for operation in (read, change):
            self.assertEqual([{"BearerAuth": []}], operation["security"])
            self.assertNotIn("x-status", operation)
            response = operation["responses"]["200"]["content"]["application/json"]["schema"]
            self.assertEqual("#/components/schemas/ComputePaygoStatus", response["allOf"][0]["$ref"])
            fields = response["allOf"][1]["properties"]
            if operation is read:
                self.assertEqual(
                    {"may_manage", "sales_open", "first_bill_at_max_nano_usd", "threshold_max_nano_usd"},
                    set(fields),
                )
            else:
                self.assertEqual({"checkout_url"}, set(fields))
        status = self.spec["components"]["schemas"]["ComputePaygoStatus"]
        self.assertEqual(["on", "suspended", "off"], status["properties"]["state"]["enum"])
        self.assertEqual(
            {"state", "threshold_nano_usd", "block_nano_usd", "bill_at_nano_usd", "cap_nano_usd",
             "period_blocks_nano_usd", "first_paid"},
            set(status["properties"]),
        )
        self.assertEqual(set(status["properties"]), set(status["required"]))
        self.assertNotIn("$ref", read["responses"]["403"])
        # a client JWT is refused in plain text, and the compute route's own refusals have a code
        refused = change["responses"]["403"]["content"]
        self.assertEqual({"application/json", "text/plain"}, set(refused))
        self.assertEqual("#/components/schemas/ComputeApiRefusal", refused["application/json"]["schema"]["$ref"])
        client = self.spec["components"]["responses"]["ClientJwtRefused"]["content"]["text/plain"]
        self.assertEqual(client, refused["text/plain"])
        self.assertIn("guest_sign_in_required", change["responses"]["403"]["description"])
        self.assertTrue(change["requestBody"]["required"])
        off, on = change["requestBody"]["content"]["application/json"]["schema"]["oneOf"]
        for variant in (off, on):
            self.assertFalse(variant["additionalProperties"])
            self.assertEqual(["on"], variant["required"])
            self.assertIs(variant["properties"]["on"]["const"], variant is on)
        self.assertEqual({"on"}, set(off["properties"]))
        limits = {"threshold_nano_usd", "bill_at_nano_usd", "cap_nano_usd"}
        self.assertEqual({"on"} | limits, set(on["properties"]))
        for name in limits:
            self.assertEqual(1, on["properties"][name]["minimum"])

    def test_compute_checkout_separates_credits_from_tiers(self):
        checkout = self.spec["paths"]["/compute/checkout"]["post"]
        credits, tier = checkout["requestBody"]["content"]["application/json"]["schema"]["oneOf"]
        for body, name in ((credits, "credits"), (tier, "tier")):
            self.assertEqual([name], body["required"])
            self.assertEqual({name}, set(body["properties"]))
            self.assertFalse(body["additionalProperties"])
        amount = credits["properties"]["credits"]
        self.assertEqual((5, 500, 5), (amount["minimum"], amount["maximum"], amount["multipleOf"]))
        self.assertEqual([1, 2, 3], tier["properties"]["tier"]["enum"])

    def test_mail_domain_changes_refuse_a_client_token(self):
        for path in ("/network/dns/connect", "/network/dns/dmarc-manage"):
            with self.subTest(path=path):
                change = self.spec["paths"][path]["post"]
                self.assertEqual([{"BearerAuth": []}], change["security"])
                self.assertEqual(
                    "#/components/responses/ClientJwtRefused",
                    change["responses"]["403"]["$ref"],
                )
                self.assertIn("503", change["responses"])

    def test_team_launch_notice_is_a_single_account_choice(self):
        route = self.spec["paths"]["/team-launch/notice"]["post"]
        self.assertEqual("teamLaunchNotice", route["operationId"])
        self.assertEqual([{"NetworkJwtAuth": []}], route["security"])
        self.assertTrue(route["requestBody"]["required"])
        content = route["requestBody"]["content"]["application/json"]
        self.assertEqual("#/components/schemas/TeamLaunchNoticeArgs", content["schema"]["$ref"])
        schemas = self.spec["components"]["schemas"]
        choice = schemas["TeamLaunchNoticeArgs"]
        self.assertEqual(["notify"], choice["required"])
        self.assertEqual({"notify": {"type": "boolean"}}, choice["properties"])
        self.assertFalse(choice["additionalProperties"])
        response = route["responses"]["200"]["content"]["application/json"]
        self.assertEqual("#/components/schemas/TeamLaunchNoticeResult", response["schema"]["$ref"])
        saved, refused = schemas["TeamLaunchNoticeResult"]["oneOf"]
        self.assertEqual(["notify"], saved["required"])
        self.assertEqual(choice["properties"], saved["properties"])
        error = refused["properties"]["error"]
        self.assertEqual(["code", "message"], error["required"])
        self.assertEqual(["guest", "limit", "off", "unauthorized"], error["properties"]["code"]["enum"])

    def test_sn_top_replica_score_distinguishes_unavailable_evidence(self):
        fleet = self.spec["components"]["schemas"]["SnTopFleet"]
        self.assertIn("replica_score", fleet["required"])
        self.assertEqual(
            ["number", "null"], fleet["properties"]["replica_score"]["type"]
        )

    def test_paths_and_shared_responses_stay_in_their_sections(self):
        paths = self.spec["paths"]
        for path in ("/privacy.txt", "/terms.txt", "/vdp.txt"):
            with self.subTest(path=path):
                self.assertIn("303", paths[path]["get"]["responses"])
                self.assertNotIn("200", paths[path]["get"]["responses"])
        status = paths["/status"]["get"]["responses"]["200"]
        self.assertEqual(
            "#/components/schemas/WarpStatusResult",
            status["content"]["application/json"]["schema"]["$ref"],
        )
        for section in self.spec["components"].values():
            self.assertFalse(any(key.startswith("/") for key in section))
        for path, method in (
            ("/network/sessions", "get"),
            ("/network/revoke-session", "post"),
            ("/network/revoke-other-sessions", "post"),
            ("/network/session-operations/{operation_id}", "get"),
        ):
            with self.subTest(path=path):
                responses = paths[path][method]["responses"]
                self.assertIn("200", responses)
                self.assertEqual(
                    "#/components/responses/ClientJwtRefused",
                    responses["403"]["$ref"],
                )

    def test_unique_exit_names_match_the_server(self):
        # model/proxy_unique_exit_model.go and model/network_client_model.go
        schemas = self.spec["components"]["schemas"]
        proxy_config = schemas["AuthNetworkClientArgs"]["properties"]["proxy_config"]
        self.assertEqual("boolean", proxy_config["properties"]["unique_exit"]["type"])
        self.assertEqual(
            ["auto", "manual", "strict"],
            [o["const"] for o in proxy_config["properties"]["unique_exit_replace"]["oneOf"]],
        )
        result = schemas["AuthNetworkClientResult"]["properties"]
        self.assertEqual(
            "#/components/schemas/ProxyExit",
            result["proxy_config_result"]["allOf"][0]["properties"]["exit"]["$ref"],
        )
        self.assertEqual("boolean", result["error"]["properties"]["no_unique_supply"]["type"])
        item = schemas["NetworkClientsResult"]["properties"]["clients"]["items"]
        self.assertEqual("#/components/schemas/ProxyExit", item["properties"]["exit"]["$ref"])
        exit = schemas["ProxyExit"]
        self.assertEqual(
            {"exit_id", "country_code", "region", "city", "exit_since", "state", "state_reason", "replace_mode", "exit_class"},
            set(exit["properties"]),
        )
        self.assertEqual(
            ["assigned", "replacing", "no_supply", "pending"],
            [o["const"] for o in exit["properties"]["state"]["oneOf"]],
        )
        rotate = self.spec["paths"]["/network/proxy/rotate-exit"]["post"]
        self.assertEqual(
            "#/components/schemas/RotateProxyExitArgs",
            rotate["requestBody"]["content"]["application/json"]["schema"]["$ref"],
        )
        self.assertEqual(
            "#/components/schemas/RotateProxyExitResult",
            rotate["responses"]["200"]["content"]["application/json"]["schema"]["$ref"],
        )
        self.assertEqual("#/components/responses/ClientJwtRefused", rotate["responses"]["403"]["$ref"])
        self.assertEqual(["client_id"], schemas["RotateProxyExitArgs"]["required"])
        self.assertEqual(
            {"no_unique_supply", "rate_limited", "message"},
            set(schemas["RotateProxyExitResult"]["properties"]["error"]["properties"]),
        )

    # the routes of sidecar DESIGN.md §7, §8 and §11 a service serves, out of the
    def test_sidecar_routes_are_documented_and_internal(self):
        # The Go route tests check each operation's implementation status.
        expected = {
            "/network/enroll": {"post"},
            "/network/config/projection": {"get", "post"},
            "/network/config/delta": {"post"},
            "/network/config/reseed": {"post"},
            "/acl/ack": {"post"},
            "/acl/invite": {"post"},
            "/acl/accept-invite": {"post"},
            "/evs/v1/repos/{repo_id}": {"put", "get", "delete"},
            "/evs/v1/repos/{repo_id}/restore": {"post"},
            "/evs/v1/repos/{repo_id}/activate": {"post"},
            "/evs/v1/repos/{repo_id}/activate/migration": {"get", "post"},
            "/evs/v1/repos/{repo_id}/reseed": {"post"},
            "/evs/v1/repos/{repo_id}/migrate": {"post"},
            "/evs/v1/repos/{repo_id}/objects": {"get"},
            "/evs/v1/repos/{repo_id}/move": {"post"},
            "/evs/v1/repos/{repo_id}/move/migration": {"post"},
            "/evs/v1/repos/{repo_id}/segments/{segment_id}": {"put"},
            "/evs/v1/repos/{repo_id}/push": {"post"},
            "/evs/v1/repos/{repo_id}/push/{push_id}/{part}": {"post"},
            "/evs/v1/repos/{repo_id}/push/{push_id}/lease": {"post"},
            "/evs/v1/repos/{repo_id}/path-epoch": {"post"},
            "/evs/v1/repos/{repo_id}/path-epoch/block": {"post"},
            "/evs/v1/repos/{repo_id}/read": {"post"},
            "/evs/v1/repos/{repo_id}/refs": {"get"},
            "/evs/v1/repos/{repo_id}/log": {"get"},
            "/evs/v1/repos/{repo_id}/slots/delete": {"post"},
            "/evs/v1/repos/{repo_id}/drops/preview": {"post"},
            "/evs/v1/repos/{repo_id}/drops/preview/{preview_id}": {"get"},
            "/evs/v1/repos/{repo_id}/drops": {"get"},
            "/evs/v1/store/objects": {"get"},
            "/evs/v1/store/object/{key}": {"get"},
            "/evs/v1/subscriptions": {"post", "get", "delete"},
        }
        methods = {"get", "put", "post", "delete", "patch"}
        paths = self.spec["paths"]
        evs_hosts = set()
        for path, want in expected.items():
            with self.subTest(path=path):
                self.assertIn(path, paths)
                item = paths[path]
                self.assertEqual(want, methods & set(item))
                for method in want:
                    operation = item[method]
                    self.assertTrue(operation["x-internal"])
                if path.startswith("/evs/"):
                    evs_hosts.add(item["servers"][0]["url"])
                    for method in want:
                        self.assertEqual([{"ServiceTokenAuth": []}], item[method]["security"])
                else:
                    self.assertNotIn("servers", item)
        # evs is one host of its own, so no path falls back to api's
        self.assertEqual(1, len(evs_hosts))
        self.assertFalse(evs_hosts & {server["url"] for server in self.spec["servers"]})
        enroll = paths["/network/enroll"]["post"]
        self.assertEqual([], enroll["security"])
        args = self.spec["components"]["schemas"]["NetworkEnrollArgs"]
        self.assertNotIn("bundle", args["properties"])

    def test_tls_routes_are_documented_with_their_credentials(self):
        # The certificate routes of §13.15 and the delegated ACME operations
        # of DESIGN-DETAILS §17.2 share api's host.
        expected = {
            ("/tls/cert-order", "post"): ["ServiceTokenAuth"],
            ("/tls/cert-order/{cert_id}", "get"): ["ServiceTokenAuth"],
            ("/tls/cert-register", "post"): ["ServiceTokenAuth"],
            ("/tls/certs", "get"): ["BearerAuth", "ServiceTokenAuth"],
            ("/tls/cert-revoke", "post"): ["BearerAuth"],
            ("/tls/custom-claim", "post"): ["ServiceTokenAuth"],
            ("/tls/custom-progress", "post"): ["ServiceTokenAuth"],
            ("/tls/custom-account", "post"): ["ServiceTokenAuth"],
            ("/tls/custom-challenge", "post"): ["ServiceTokenAuth"],
            ("/tls/custom-challenge/{challenge_id}", "get"): ["ServiceTokenAuth"],
        }
        methods = {"get", "put", "post", "delete", "patch"}
        paths = self.spec["paths"]
        self.assertEqual(
            {path for path, _ in expected},
            {path for path in paths if path.startswith("/tls/")},
        )
        for (path, method), schemes in expected.items():
            with self.subTest(path=path, method=method):
                item = paths[path]
                self.assertEqual({method}, methods & set(item))
                self.assertNotIn("servers", item)
                operation = item[method]
                self.assertTrue(operation["x-internal"])
                self.assertEqual([{scheme: []} for scheme in schemes], operation["security"])
        # the bodies' fields are sidecar tls_api.go's JSON names, which its
        # TestTlsBodiesKeepTheirWireNames pins on that side
        schemas = self.spec["components"]["schemas"]
        fields = {
            "TlsCertOrderArgs": {"csr", "attestation", "replaces"},
            "TlsCertOrderResult": {"cert_id", "state", "retry_after_ms"},
            "TlsCertOrderStatus": {"state", "retry_after_ms", "chain", "ari_window_start", "ari_window_end"},
            "TlsCertsResult": {"certs", "queued_csrs", "accounts"},
            "TlsCertRegisterArgs": {"cert_id", "claim_seq", "chain", "account_uri", "ari_window_start", "ari_window_end"},
            "TlsCertRevokeArgs": {"cert_id", "key_compromise"},
            "TlsCertRecord": {
                "cert_id", "network_id", "client_id", "sidecar_id", "identifier_set_sha256",
                "spki_sha256", "attestation", "csr", "ca", "account_uri", "profile", "serial",
                "not_before", "not_after", "ari_window_start", "ari_window_end", "state",
                "state_time", "successor_cert_id", "chain", "revocation_reason",
                "custom_host", "custom_domain", "custom_reason", "wait_ms", "host_ready", "owner",
            },
        }
        for name, want in fields.items():
            with self.subTest(schema=name):
                self.assertEqual(want, set(schemas[name]["properties"]))
        self.assertEqual(
            [
                "queued", "ordering", "waiting_dns", "issued", "failed", "revoking", "revoked", "expired",
                "custom_queued", "custom_ordering", "custom_issued", "custom_revoking",
            ],
            schemas["TlsCertState"]["enum"],
        )

    def test_socket_routes_are_documented_with_their_credentials(self):
        # sidecar DESIGN.md §9.15's routes. The four protected routes take
        # a sockets service token, POST /socket/listeners, the listeners list
        # (§9.6; D-SOCK-21, D-SOCK-22), among them. GET /socket/keys is public.
        # sockets serves them on one host of its own, never api's, so each
        # stays planned and out of the public api until it does.
        expected = {
            ("/socket/registrations", "post"): [{"ServiceTokenAuth": []}],
            ("/socket/find", "post"): [{"ServiceTokenAuth": []}],
            ("/socket/list", "get"): [{"ServiceTokenAuth": []}],
            ("/socket/listeners", "post"): [{"ServiceTokenAuth": []}],
            ("/socket/keys", "get"): [],
        }
        methods = {"get", "put", "post", "delete", "patch"}
        paths = self.spec["paths"]
        self.assertEqual(
            {path for path, _ in expected},
            {path for path in paths if path.startswith("/socket/")},
        )
        hosts = set()
        for (path, method), security in expected.items():
            with self.subTest(path=path, method=method):
                item = paths[path]
                self.assertEqual({method}, methods & set(item))
                hosts.add(item["servers"][0]["url"])
                operation = item[method]
                self.assertTrue(operation["x-internal"])
                self.assertEqual(security, operation["security"])
        # one host of its own, so no path falls back to api's
        self.assertEqual(1, len(hosts))
        self.assertFalse(hosts & {server["url"] for server in self.spec["servers"]})
        # the bodies' fields are sidecar socket_api.go's JSON names, which its
        # TestSocketRouteBodyNames pins on that side
        schemas = self.spec["components"]["schemas"]
        fields = {
            "SocketRegistrationsArgs": {"set_version", "key_start", "key_end", "registrations"},
            "SocketRegistration": {
                "name", "name_token", "sealed_name", "listen_id", "protocol", "version", "alpn",
                "app_mode", "weight", "max_streams", "exclusive", "affinity", "serving", "draining",
                "inflight", "claim",
            },
            "SocketRegistrationsResult": {
                "statuses", "set_version", "server_time", "ticket_keys", "lease_ticket_keys",
                "urnetwork_edge", "streams_stopped", "error",
            },
            "SocketError": {"code", "retry_after_ms"},
            "SocketTicketKey": {"key_id", "public_key", "expire_time_millis"},
            "SocketFindArgs": {
                "name", "name_token", "network_id", "affinity_key", "failed_tickets", "client_ids",
            },
            "SocketFailedTicket": {"ticket", "reason"},
            "SocketFindTicket": {"ticket", "claim"},
            "SocketFindResult": {"primary", "backup", "error"},
            "SocketListName": {"name", "name_token", "sealed_name"},
            "SocketListResult": {"names", "next_cursor", "error"},
            "SocketListenersArgs": {"name", "name_token", "cursor"},
            "SocketListenersEntry": {
                "listener_client_id", "sidecar_id", "listen_id", "protocol", "version", "alpn",
                "app_mode", "store_genesis", "serving", "draining", "claim",
            },
            "SocketListenersResult": {"listeners", "cursor", "error"},
            "SocketKeysResult": {"keys"},
        }
        for name, want in fields.items():
            with self.subTest(schema=name):
                self.assertEqual(want, set(schemas[name]["properties"]))
        enums = {
            "SocketRegistrationStatus": ["ok", "revoked", "denied", "taken", "invalid"],
            "SocketErrorCode": [
                "no_listener", "busy", "denied", "quota", "unavailable", "stale", "invalid",
            ],
            "SocketFailedReason": ["timeout", "refused"],
        }
        for name, want in enums.items():
            with self.subTest(schema=name):
                self.assertEqual(want, schemas[name]["enum"])
        # a dial's protocol, version and ALPN stay off the wire until the
        # metadata list names them for Find (plan-SOCK-metadata-rows)
        self.assertFalse(
            {"protocol", "min_version", "alpn"} & set(schemas["SocketFindArgs"]["properties"])
        )

    def test_served_evs_routes_answer_in_evs_messages(self):
        # plan-EVS1-format-bytes #8: evs's bodies are evs.proto messages as
        # application/x-protobuf, but a segment's raw bytes, and every answer but
        # a 200 is an EvsRefusalReply (connect-m1-c11-route-scope #2: the task
        # that serves a route fixes its encoding as it lifts planned)
        paths = self.spec["paths"]
        refusal = {"$ref": "#/components/schemas/EvsRefusalReply"}
        evs_operations = (
            (path, method, operation)
            for path, item in paths.items()
            if path.startswith("/evs/")
            for method, operation in item.items()
            if method in {"get", "post", "put", "delete", "patch", "head"}
            and operation.get("x-status") != "planned"
        )
        for path, method, operation in evs_operations:
            with self.subTest(path=path, method=method):
                self.assertEqual([{"ServiceTokenAuth": []}], operation["security"])
                for status, response in operation["responses"].items():
                    if status.startswith("2"):
                        continue
                    self.assertEqual({"application/x-protobuf": {"schema": refusal}}, response["content"], status)
        create = paths["/evs/v1/repos/{repo_id}"]["put"]
        self.assertNotIn("requestBody", create)
        self.assertNotIn("content", create["responses"]["200"])
        upload = paths["/evs/v1/repos/{repo_id}/segments/{segment_id}"]["put"]
        self.assertEqual({"application/octet-stream"}, set(upload["requestBody"]["content"]))
        self.assertEqual(
            {"application/x-protobuf": {"schema": {"$ref": "#/components/schemas/EvsUploadReceipt"}}},
            upload["responses"]["200"]["content"],
        )
        schemas = self.spec["components"]["schemas"]
        for name in ("EvsRefusalReply", "EvsUploadReceipt"):
            self.assertEqual({"type": "string", "format": "binary"}, {key: schemas[name][key] for key in ("type", "format")})

    def test_evs_repo_objects_exposes_moved_destination(self):
        operation = self.spec["paths"]["/evs/v1/repos/{repo_id}/objects"]["get"]
        moved = operation["responses"]["409"]
        self.assertIn("`MOVED`", moved["description"])
        self.assertIn("`moved_to`", moved["description"])
        self.assertEqual(
            "#/components/schemas/EvsRefusalReply",
            moved["content"]["application/x-protobuf"]["schema"]["$ref"],
        )

    def test_migration_ref_inventory_pages_physical_heads(self):
        refs = self.spec["paths"]["/evs/v1/repos/{repo_id}/refs"]["get"]
        query = {p["name"]: p for p in refs["parameters"] if p.get("in") == "query"}
        self.assertIn("moved_after", query)
        self.assertEqual("^([0-9a-f]{32})?$", query["refs_after"]["schema"]["pattern"])
        self.assertEqual(
            {"type": "integer", "minimum": 1, "maximum": 128, "default": 128},
            query["limit"]["schema"],
        )
        page = refs["responses"]["200"]
        self.assertEqual("^([0-9a-f]{32}|end)$", page["headers"]["Evs-Refs-Next"]["schema"]["pattern"])
        self.assertEqual(
            "#/components/schemas/EvsRefsReply",
            page["content"]["application/x-protobuf"]["schema"]["$ref"],
        )

    def test_team_launch_answer_contract(self):
        schemas = self.spec["components"]["schemas"]
        for method, path in (
            ("get", "/onboarding/feedback/{token}"),
            ("post", "/onboarding/answer"),
            ("post", "/onboarding/answer/call"),
        ):
            self.assertEqual([], self.spec["paths"][path][method]["security"])
        self.assertCountEqual(
            ["machines", "domain", "agents", "files", "security", "other", "bill", "labs"],
            schemas["OnboardingAnswer"]["enum"],
        )
        self.assertCountEqual(
            ["ops", "dev", "product", "general", "security", "labs"],
            schemas["OnboardingFollowUp"]["enum"],
        )
        read = schemas["OnboardingFeedbackTokenResult"]["properties"]
        self.assertEqual(["team-2"], read["answer_version"]["enum"])
        self.assertEqual("string", read["locale"]["type"])
        saved = schemas["OnboardingAnswerResult"]["properties"]
        self.assertEqual("boolean", saved["call_available"]["type"])
        call = schemas["OnboardingAnswerCallArgs"]
        self.assertEqual(["token"], call["required"])
        self.assertEqual(saved["answer"]["$ref"], call["properties"]["answer"]["$ref"])
        self.assertIn("team-2", call["properties"]["answer"]["description"])

    def test_self_account_and_team_deletion_have_separate_targets(self):
        paths = self.spec["paths"]
        schemas = self.spec["components"]["schemas"]
        account = paths["/auth/network-delete"]["post"]
        self.assertNotIn("requestBody", account)
        self.assertIn("last_team_owner", account["description"])
        self.assertIn("deleted_network_id", account["description"])
        result_schema = schemas["NetworkDeleteResult"]
        self.assertNotIn("deleted_network_id", result_schema["required"])
        self.assertEqual("uuid", result_schema["properties"]["deleted_network_id"]["format"])
        examples = account["responses"]["200"]["content"]["application/json"]["examples"]
        self.assertEqual({}, examples["deleted"]["value"])
        self.assertEqual({"deleted_network_id"}, set(examples["personalNetworkDeleted"]["value"]))
        team = paths["/network/team-delete"]["post"]
        self.assertTrue(team["requestBody"]["required"])
        self.assertEqual(
            "#/components/schemas/NetworkTeamDeleteArgs",
            team["requestBody"]["content"]["application/json"]["schema"]["$ref"],
        )
        args = schemas["NetworkTeamDeleteArgs"]
        fields = {"network_id", "network_name", "member_id"}
        self.assertEqual(fields, set(args["required"]))
        self.assertEqual(fields, set(args["properties"]))
        for action in (team, account):
            result = action["responses"]["200"]["content"]["application/json"]["schema"]["$ref"]
            self.assertEqual("#/components/schemas/NetworkDeleteResult", result)
        refusal = schemas["NetworkDeleteResult"]["properties"]["error"]["properties"]
        self.assertEqual({"message", "code", "team_network_id", "team_network_name"}, set(refusal))
        for path, method in (("/subscription/details", "get"), ("/stripe/customer-portal", "post")):
            parameters = paths[path][method]["parameters"]
            guard = next(item for item in parameters if item["name"] == "account_deletion")
            self.assertEqual("query", guard["in"])
            self.assertEqual("boolean", guard["schema"]["type"])

    def test_team_routes_are_served(self):
        # TEAM-M6-01 serves §7.5's team-create and member list: out of the
        # planned list, the network credential's (403 for a client token), the
        # list refused outside the team tier with a QuotaRefusal, and no member
        # field for a group, a tag, a device name or an admission (owner
        # decision 46)
        paths = self.spec["paths"]
        schemas = self.spec["components"]["schemas"]
        for path, method in (("/network/team-create", "post"), ("/network/team-delete", "post"), ("/network/member-leave", "post"), ("/network/member-suspend", "post"), ("/network/member-restore", "post"), ("/network/members", "get")):
            with self.subTest(path=path, method=method):
                operation = paths[path][method]
                self.assertNotIn("x-status", operation)
                self.assertNotIn("x-internal", operation)
                self.assertEqual([{"BearerAuth": []}], operation["security"])
                self.assertEqual("#/components/responses/ClientJwtRefused", operation["responses"]["403"]["$ref"])
                self.assertIn("503", operation["responses"])
        self.assertEqual(
            "#/components/schemas/QuotaRefusal",
            paths["/network/members"]["get"]["responses"]["402"]["content"]["application/json"]["schema"]["$ref"],
        )
        self.assertEqual(
            {"member_id", "user_id", "email", "role", "rights", "pending", "waiting_for_seat", "suspended", "removal_waits", "reauth_deadline"},
            set(schemas["NetworkMember"]["properties"]),
        )
        self.assertEqual({"network_name"}, set(schemas["NetworkTeamCreateArgs"]["properties"]))

    def test_cloud_invite_only_takes_lifetime(self):
        invite = self.spec["paths"]["/sidecar/cloud-invite"]["post"]
        self.assertTrue(invite["x-internal"])
        self.assertEqual([{"BearerAuth": []}], invite["security"])
        proof, = invite["parameters"]
        self.assertEqual(("DPoP", "header", True), (
            proof["name"], proof["in"], proof["required"],
        ))
        self.assertNotIn("x-request-option", proof)
        self.assertEqual(
            "#/components/responses/SidecarProofRefused",
            invite["responses"]["403"]["$ref"],
        )
        schemas = self.spec["components"]["schemas"]
        args = schemas["SidecarCloudInviteArgs"]
        self.assertFalse(args["additionalProperties"])
        self.assertEqual(["duration_seconds"], args["required"])
        self.assertEqual({"duration_seconds"}, set(args["properties"]))
        seconds = args["properties"]["duration_seconds"]
        self.assertEqual((300, 900), (seconds["minimum"], seconds["maximum"]))
        result = schemas["SidecarCloudInviteResult"]
        self.assertFalse(result["additionalProperties"])
        self.assertEqual(["auth_key"], result["required"])
        self.assertEqual({"auth_key"}, set(result["properties"]))

    def test_auth_key_routes_are_served(self):
        # TEAM-M1-03 serves §7.8's auth key routes: out of the planned list,
        # the network credential's (403 for a client token), and the bundle never
        # a field of any of them
        paths = self.spec["paths"]
        schemas = self.spec["components"]["schemas"]
        for path, methods in {"/network/auth-keys": {"get", "post"}, "/network/auth-key-revoke": {"post"}}.items():
            for method in methods:
                with self.subTest(path=path, method=method):
                    operation = paths[path][method]
                    self.assertNotIn("x-status", operation)
                    self.assertNotIn("x-internal", operation)
                    self.assertEqual([{"BearerAuth": []}], operation["security"])
                    self.assertEqual("#/components/responses/ClientJwtRefused", operation["responses"]["403"]["$ref"])
        self.assertEqual({"bundle_still_admits", "note", "error"}, set(schemas["NetworkAuthKeyRevokeResult"]["properties"]))
        for name in ("NetworkAuthKey", "NetworkAuthKeyCreateArgs", "NetworkAuthKeyCreateResult", "NetworkAuthKeyRevokeResult"):
            self.assertNotIn("bundle", schemas[name]["properties"])
        self.assertLessEqual({"scopes", "duration_seconds"}, set(schemas["CreateApiKeyArgs"]["properties"]))

    def test_compute_reserve_reads_and_explicit_choices(self):
        path = self.spec["paths"]["/compute/reserve"]
        self.assertEqual({"get", "post"}, set(path))
        read, change = path["get"], path["post"]
        for operation, name, answer in ((read, "computeReserve", "ComputeReserveListAnswer"),
                                        (change, "computeSetReserve", "ComputeReserveChangeAnswer")):
            self.assertEqual(name, operation["operationId"])
            self.assertNotIn("x-internal", operation)
            self.assertNotIn("x-status", operation)
            self.assertEqual([{"BearerAuth": []}], operation["security"])
            replies = operation["responses"]
            self.assertEqual("#/components/schemas/" + answer,
                             replies["200"]["content"]["application/json"]["schema"]["$ref"])
            self.assertIn("credential_refused", replies["403"]["description"])
            self.assertLessEqual({"400", "401", "403", "500", "503"}, set(replies))
        self.assertNotIn("requestBody", read)
        filter_by, = read["parameters"]
        self.assertEqual(("query", "enclave_id", False, "uuid"),
                         (filter_by["in"], filter_by["name"], filter_by["required"], filter_by["schema"]["format"]))
        self.assertIn("network's credential", read["description"])
        self.assertNotIn("parameters", change)
        body = change["requestBody"]
        self.assertTrue(body["required"])
        self.assertEqual("#/components/schemas/ComputeReserveChange",
                         body["content"]["application/json"]["schema"]["$ref"])
        for term in ("untagged member device", "exact sponsor device", "indexer enclave", "Owner or Admin",
                     "Delegation", "kind 19", "unfunded"):
            self.assertIn(term, change["description"])
        for status, code in (("403", "role_required"), ("404", "enclave_unknown"), ("409", "enclave_stopped")):
            self.assertIn(code, change["responses"][status]["description"])
        schemas = self.spec["components"]["schemas"]
        args = schemas["ComputeReserveChange"]
        self.assertFalse(args["additionalProperties"])
        self.assertEqual(["enclave_id", "on"], args["required"])
        self.assertEqual({"enclave_id", "on"}, set(args["properties"]))
        self.assertEqual("boolean", args["properties"]["on"]["type"])
        self.assertEqual("00000000-0000-0000-0000-000000000000", args["properties"]["enclave_id"]["not"]["const"])
        reserve = {"$ref": "#/components/schemas/ComputeReserveBody"}
        self.assertEqual(reserve, schemas["ComputeReserveListAnswer"]["properties"]["reserves"]["items"])
        row = schemas["ComputeReserveBody"]
        self.assertEqual({"end_time_ms"}, set(row["properties"]) - set(row["required"]))
        self.assertEqual(["person", "tier_renewal", "balance_renewal"], row["properties"]["source"]["enum"])
        answer = schemas["ComputeReserveChangeAnswer"]
        self.assertEqual({"reserve", "returned_nano_usd", "unfunded", "need_nano_usd", "available_nano_usd"},
                         set(answer["required"]))
        self.assertEqual([reserve, {"type": "null"}], answer["properties"]["reserve"]["oneOf"])

    def test_compute_broker_counts_a_topup_without_the_payment(self):
        path = self.spec["paths"]["/v1/budget/topup"]
        self.assertEqual([{"url": "https://compute.bringyour.com"}], path["servers"])
        operation = path["post"]
        self.assertTrue(operation["x-internal"])
        self.assertNotIn("x-status", operation)
        self.assertEqual("computeBudgetTopup", operation["operationId"])
        self.assertEqual([{"ServiceTokenAuth": []}], operation["security"])
        key, = operation["parameters"]
        self.assertEqual(("header", "Idempotency-Key", True, "uuid"),
                         (key["in"], key["name"], key["required"], key["schema"]["format"]))
        for term in ("google.protobuf.Struct", "agent_id", "quantity", "payment-derived ID only",
                     "without counting twice", "voided entry", "/compute/credits/x402"):
            self.assertIn(term, operation["description"])
        self.assertTrue(operation["requestBody"]["required"])
        replies = operation["responses"]
        self.assertIn("google.protobuf.StringValue", replies["200"]["description"])
        for message in (operation["requestBody"], replies["200"]):
            self.assertEqual({"application/x-protobuf": {"schema": {"type": "string", "format": "binary"}}},
                             message["content"])
        for status, refusal in (("400", "ComputeInvalid"), ("401", "ComputeUnauthenticated"),
                                ("402", "ComputeInsufficientQuota"), ("403", "ComputeScope"),
                                ("429", "ComputeHeld"), ("503", "ComputeUnavailable")):
            self.assertEqual("#/components/responses/" + refusal, replies[status]["$ref"])

    def test_compute_device_payment_uses_only_the_broker_entry(self):
        operation = self.spec["paths"]["/compute/credits/x402"]["post"]
        self.assertTrue(operation["x-internal"])
        self.assertNotIn("x-status", operation)
        self.assertEqual([{"BearerAuth": []}], operation["security"])
        self.assertEqual("computeCreditsX402", operation["operationId"])
        payment, = operation["parameters"]
        self.assertEqual(("header", "PAYMENT-SIGNATURE", False),
                         (payment["in"], payment["name"], payment["required"]))
        body = operation["requestBody"]
        self.assertTrue(body["required"])
        self.assertEqual({"$ref": "#/components/schemas/ComputeDeviceCreditsArgs"},
                         body["content"]["application/json"]["schema"])
        args = self.spec["components"]["schemas"]["ComputeDeviceCreditsArgs"]
        self.assertFalse(args["additionalProperties"])
        self.assertEqual(["sku_id", "quantity"], args["required"])
        self.assertEqual({"sku_id", "quantity"}, set(args["properties"]))
        self.assertEqual(["compute_credits"], args["properties"]["sku_id"]["enum"])
        quantity = args["properties"]["quantity"]
        self.assertEqual(("integer", 1, 20), (quantity["type"], quantity["minimum"], quantity["maximum"]))
        for term in ("strict_exp", "/x402/purchase", "one-use broker approval", "before settlement"):
            self.assertIn(term, operation["description"])
        replies = operation["responses"]
        self.assertIn("PAYMENT-REQUIRED", replies["402"]["headers"])
        self.assertIn("PAYMENT-RESPONSE", replies["200"]["headers"])
        self.assertIn("text/plain", replies["403"]["content"])
        self.assertEqual({"application/json", "text/plain"}, set(replies["503"]["content"]))
        self.assertEqual({"200", "400", "401", "402", "403", "404", "409", "500", "502", "503"}, set(replies))
        general = self.spec["paths"]["/x402/purchase"]["post"]
        self.assertNotIn("x-internal", general)
        self.assertEqual(["PAYMENT-SIGNATURE", "X-PAYMENT"],
                         [param["name"] for param in general["parameters"] if param.get("in") == "header"])

    def test_crypto_credit_invoice_requires_steps_and_preserves_the_refund_choice(self):
        schemas = self.spec["components"]["schemas"]
        args = schemas["CreateCryptoPaymentIntentArgs"]
        props = args["properties"]
        self.assertEqual(["data_1tib", "data_10tib", "compute_credits"], props["item_id"]["enum"])
        self.assertNotIn("quantity", args["required"])
        count = {"type": "integer", "format": "int64", "minimum": 0, "maximum": 20}
        self.assertEqual(count, {k: props["quantity"][k] for k in count})
        self.assertEqual({"required": ["item_id"], "properties": {"item_id": {"const": "compute_credits"}}}, args["if"])
        self.assertEqual({"required": ["quantity"], "properties": {"quantity": {"minimum": 1}}}, args["then"])
        self.assertEqual({"properties": {"quantity": {"const": 0}}}, args["else"])
        for name in ("CryptoPaymentQuoteArgs", "CreateDataCryptoPaymentIntentArgs"):
            self.assertNotIn("quantity", schemas[name]["properties"])
            self.assertNotIn("compute_credits", schemas[name]["properties"]["item_id"]["enum"])
        for name in ("CryptoPaymentIntentResult", "CryptoPaymentStatusResult"):
            result = schemas[name]
            self.assertNotIn("quantity", result["required"])
            quantity = result["properties"]["quantity"]
            self.assertEqual(dict(count, minimum=1), {k: quantity[k] for k in count})
            self.assertIn("Omitted on all other invoices", quantity["description"])
        path = self.spec["paths"]["/pay/crypto/intent"]["post"]
        media = path["requestBody"]["content"]["application/json"]
        self.assertEqual({"asset": "btc", "item_id": "compute_credits", "quantity": 2},
                         media["examples"]["computeCredits"]["value"])
        for code in ("invalid_request", "guest_sign_in_required", "plan_unavailable", "item_unavailable",
                     "sales_closed", "daily_limit", "balance_cap", "rate_limited", "start_failed"):
            self.assertIn(code, path["description"])
            self.assertIn(code, schemas["PurchaseError"]["properties"]["code"]["description"])
        self.assertIn("keeps the original choice", path["description"])
        self.assertIn("creator", schemas["CryptoPaymentStatusResult"]["properties"]["refund_code"]["description"])

    def test_public_x402_step_count_is_optional_only_on_the_ordinary_purchase(self):
        schemas = self.spec["components"]["schemas"]
        sku = schemas["X402Sku"]
        for name in ("quantity", "quantity_max"):
            self.assertNotIn(name, sku["required"])
            value = sku["properties"][name]
            self.assertEqual(("integer", 1, 20), (value["type"], value["minimum"], value["maximum"]))
        purchase = schemas["X402PurchaseArgs"]
        self.assertEqual(["sku_id"], purchase["required"])
        self.assertEqual({"properties": {"sku_id": {"const": "compute_credits"}}}, purchase["if"])
        self.assertEqual({"properties": {"quantity": {"maximum": 1}}}, purchase["else"])
        quantity = purchase["properties"]["quantity"]
        self.assertEqual(("integer", 0, 20), (quantity["type"], quantity["minimum"], quantity["maximum"]))
        self.assertIn("Zero or omission means one", quantity["description"])
        general = self.spec["paths"]["/x402/purchase"]["post"]
        self.assertIn("text/plain", general["responses"]["403"]["content"])
        self.assertEqual(["PAYMENT-SIGNATURE", "X-PAYMENT"],
                         [param["name"] for param in general["parameters"] if param.get("in") == "header"])
        device = schemas["ComputeDeviceCreditsArgs"]
        self.assertIn("quantity", device["required"])
        self.assertEqual(1, device["properties"]["quantity"]["minimum"])

    def test_256gib_pack_is_sold_over_x402_and_gamma_only(self):
        # config/all/pro.yml: data_256gib, 256 GiB for $0.75, the pack for
        # clients with a $1 per-payment cap, rails [x402, gamma] (the owner,
        # 2026-11-11). The server refuses it on every other path.
        pack = "data_256gib"
        schemas = self.spec["components"]["schemas"]
        paths = self.spec["paths"]

        for name, field in (
            ("GammaTermsItem", "item_id"),
            ("CreateGammaPaymentIntentArgs", "item_id"),
            ("GammaSettingsArgs", "topup_item_id"),
        ):
            with self.subTest(schema=name):
                self.assertIn(pack, schemas[name]["properties"][field]["enum"])
        terms = paths["/pay/gamma/terms"]["get"]["responses"]["200"]
        for name, example in terms["content"]["application/json"]["examples"].items():
            with self.subTest(example=name):
                items = {
                    item["item_id"]: item
                    for item in example["value"]["items"]
                    if "item_id" in item
                }
                self.assertEqual("0.75", items[pack]["price_gamma"])
                self.assertEqual(0.75, items[pack]["price_usd"])
                self.assertEqual("0.75", items[pack]["min_daily_cap_gamma"])
        self.assertIn(pack, paths["/pay/gamma/intent"]["post"]["description"])

        skus = paths["/x402/skus"]["get"]["description"]
        self.assertIn(pack, skus)
        self.assertIn("$0.75", skus)
        self.assertIn("$1 per-payment cap", skus)
        self.assertIn(pack, schemas["X402Sku"]["properties"]["sku_id"]["description"])
        self.assertIn(pack, paths["/x402/purchase"]["post"]["description"])

        # card, the crypto invoices and USDC by Solana Pay never offer it
        for name in (
            "PayDataCheckoutArgs",
            "PayDataSolanaIntentArgs",
            "PayDataSolanaStatusResult",
            "CryptoPaymentQuoteArgs",
            "CreateCryptoPaymentIntentArgs",
            "CreateDataCryptoPaymentIntentArgs",
        ):
            with self.subTest(schema=name):
                enum = schemas[name]["properties"]["item_id"]["enum"]
                allowed = ["data_1tib", "data_10tib"]
                if name == "CreateCryptoPaymentIntentArgs":
                    allowed.append("compute_credits")
                self.assertEqual(allowed, enum)
                self.assertNotIn(pack, enum)
        card = schemas["StripeCreateCheckoutSessionArgs"]["properties"]["item_id"]
        self.assertIn(pack, card["description"])
        self.assertIn("item_unavailable", card["description"])

    def test_agents_are_not_sold_ur_pro(self):
        # the owner, 2026-12-18: "agents don't buy UR pro. They buy teams with
        # x402". The server lists and quotes no Pro month (server
        # controller/x402_agent_refusal.go)
        schemas = self.spec["components"]["schemas"]
        paths = self.spec["paths"]
        create = paths["/network/auth-client"]["post"]
        purchase = paths["/x402/purchase"]["post"]["description"]
        for name, text in (
            ("auth-client", create["description"]),
            ("auth-client 402", create["responses"]["402"]["description"]),
            ("purchase", purchase),
        ):
            with self.subTest(text=name):
                words = " ".join(text.split())
                self.assertNotIn("terms for a Pro month", words)
                self.assertNotIn("can buy `pro_1month`", words)
                self.assertNotIn("of a Pro month", words)
                self.assertIn("Team month", words)
        self.assertIn("`pro_1month` is not sold", purchase)
        skus = " ".join(paths["/x402/skus"]["get"]["description"].split())
        self.assertNotIn("pro_1month", skus)
        self.assertIn("a person can add a plan at https://ur.io", skus)
        self.assertIn(
            "Never `pro_1month`",
            schemas["X402Sku"]["properties"]["sku_id"]["description"],
        )
        services = paths["/pay/gamma/services.json"]["get"]["responses"]["200"]
        document = services["content"]["application/json"]["examples"]["document"]
        self.assertNotIn("UR Pro", document["value"]["description"])

    def test_guest_pays_first_and_adds_a_sign_in_after(self):
        # server controller/purchase_guest.go: no route refuses a guest's
        # purchase. A client learns from the balance that it can pay, and that
        # what it paid for has no sign-in yet
        for path, route in self.spec["paths"].items():
            for method, operation in route.items():
                if isinstance(operation, dict):
                    with self.subTest(path=path, method=method):
                        self.assertNotIn("guest_sign_in_required", operation.get("description", ""))
        schemas = self.spec["components"]["schemas"]
        balance = schemas["SubscriptionBalanceResult"]
        for field in ("guest_can_pay", "paid_without_sign_in"):
            with self.subTest(field=field):
                self.assertEqual("boolean", balance["properties"][field]["type"])
                self.assertNotIn(field, balance.get("required", []))
        # a sign-in of another account leaves both accounts as they are
        add_auth_error = schemas["AddAuthResult"]["properties"]["error"]
        self.assertIn("`sign_in_in_use`", add_auth_error["properties"]["code"]["description"])

    def test_plan_change_names_what_a_confirmation_sends_back(self):
        # server controller/subscription_stripe_plan_change.go: the change
        # charges exactly the amount the preview showed, or nothing
        paths = self.spec["paths"]
        schemas = self.spec["components"]["schemas"]
        preview = schemas["StripePlanChangePreviewResult"]["properties"]
        args = schemas["StripePlanChangeArgs"]
        self.assertEqual({"plan", "proration_time", "amount_due"}, set(args["required"]))
        for field in ("proration_time", "amount_due"):
            with self.subTest(field=field):
                self.assertEqual(
                    {k: v for k, v in preview[field].items() if k != "description"},
                    {k: v for k, v in args["properties"][field].items() if k != "description"},
                )
        example = paths["/subscription/stripe/plan-change/preview"]["post"]["responses"]["200"]
        shown = example["content"]["application/json"]["examples"]["tenDaysUsed"]["value"]
        self.assertEqual(
            shown["price"]["amount_micros"] - shown["credit"]["amount_micros"],
            shown["amount_due"]["amount_micros"],
        )
        sent = paths["/subscription/stripe/plan-change"]["post"]["requestBody"]["content"]["application/json"]["example"]
        self.assertEqual(shown["amount_due"], sent["amount_due"])
        self.assertEqual(shown["proration_time"], sent["proration_time"])

    def test_card_plan_is_sold_beside_another_plan(self):
        # server controller/subscription_stripe_paid_ahead.go: a card plan is
        # refused only beside a card plan, and starts after the days already
        # paid for. What was paid has a field of its own in the balance, since
        # clients name the payment
        balance = self.spec["components"]["schemas"]["SubscriptionBalanceResult"]
        for field in ("crypto_other_plan", "card_other_plan", "gamma_other_plan"):
            with self.subTest(field=field):
                self.assertEqual("#/components/schemas/CryptoOtherPlan", balance["properties"][field]["$ref"])
                self.assertNotIn(field, balance["required"])
        self.assertEqual("date-time", balance["properties"]["paid_time_end"]["format"])
        self.assertNotIn("paid_time_end", balance["required"])
        self.assertEqual("boolean", balance["properties"]["store_overlap_added"]["type"])
        self.assertNotIn("store_overlap_added", balance["required"])
        for path in ("/stripe/create-checkout-session", "/subscription/stripe/payment-sheet"):
            with self.subTest(path=path):
                description = " ".join(self.spec["paths"][path]["post"]["description"].split())
                self.assertIn("sold beside any plan that is not a card plan", description)

    def test_gamma_documents_the_second_purchase_and_the_deletion_refusal(self):
        # server controller/gamma_controller.go: a Gamma plan is sold beside
        # another Pro plan and starts after its paid days (the owner,
        # 2026-12-22), and is never refused for a Gamma charge being made: it
        # waits for that one, and expires with payment_in_progress when it
        # takes too long. A plan's status is covered, with already_subscribed,
        # only while another Gamma plan charge pays for the same days. Account
        # deletion waits for a Gamma charge in flight
        schemas = self.spec["components"]["schemas"]
        paths = self.spec["paths"]
        code = schemas["GammaPaymentError"]["properties"]["code"]
        self.assertIn("already_subscribed", code["enum"])
        self.assertIn("already_subscribed", code["description"])

        intent = paths["/pay/gamma/intent"]["post"]
        self.assertIn("replaces it", intent["description"])
        intent_text = " ".join(intent["description"].split())
        self.assertIn("sold beside any other plan", intent_text)
        self.assertIn("plan is sold as a second purchase", intent_text)
        self.assertIn("a request with a key of its own is a second purchase", intent_text)
        self.assertIn("`gamma_other_plan`", intent["description"])
        examples = intent["responses"]["200"]["content"]["application/json"]["examples"]
        self.assertNotIn("renewalBeingCharged", examples)
        self.assertNotIn("otherProRenews", examples)

        status = paths["/pay/gamma/status"]["post"]
        self.assertIn("covered", status["description"])
        self.assertIn("already_subscribed", status["description"])
        covered = status["responses"]["200"]["content"]["application/json"]["examples"]["covered"]["value"]
        self.assertEqual("seen", covered["status"])
        self.assertEqual("already_subscribed", covered["error"]["code"])
        ended = status["responses"]["200"]["content"]["application/json"]["examples"]["waitEnded"]["value"]
        self.assertEqual("expired", ended["status"])
        self.assertEqual("payment_in_progress", ended["error"]["code"])
        self.assertIn(ended["error"]["code"], code["enum"])

        settings = paths["/pay/gamma/settings"]["post"]
        self.assertNotIn("already_subscribed", settings["description"])

        delete = paths["/auth/network-delete"]["post"]
        self.assertIn("Pay with Gamma charge in flight", delete["description"])
        in_flight = delete["responses"]["200"]["content"]["application/json"]["examples"]["gammaChargeInFlight"]
        self.assertIn("Gamma payment", in_flight["value"]["error"]["message"])

    def test_gamma_settings_document_what_a_switch_turned_off_cancels(self):
        # server controller/gamma_controller.go SetGammaSettings: a switch
        # turned off cancels the automatic charges it governs not yet sent; one
        # already sent is listed in charging and said in notice; an upgrade at
        # the client limit needs auto_renew too
        schemas = self.spec["components"]["schemas"]
        settings = self.spec["paths"]["/pay/gamma/settings"]
        get = " ".join(settings["get"]["description"].split())
        self.assertIn("at most once a day, while `auto_renew` is on too", get)
        self.assertIn("`charging`", get)
        post = " ".join(settings["post"]["description"].split())
        self.assertIn("cancels the open automatic charges it governs", post)
        self.assertIn("can still be charged this once", post)
        self.assertIn("`charging`", post)
        self.assertIn("`notice`", post)

        result = schemas["GammaSettingsResult"]["properties"]
        self.assertEqual("#/components/schemas/GammaSettingsCharge", result["charging"]["items"]["$ref"])
        self.assertEqual("string", result["notice"]["type"])
        charge = schemas["GammaSettingsCharge"]["properties"]
        self.assertEqual(["renew", "topup", "seat"], charge["purpose"]["enum"])
        self.assertEqual(["confirming"], charge["status"]["enum"])
        for name in ("intent_id", "plan", "item_id", "amount_gamma"):
            self.assertIn(name, charge)

        examples = settings["post"]["responses"]["200"]["content"]["application/json"]["examples"]
        charging = examples["chargingOnceMore"]["value"]
        self.assertEqual(False, charging["auto_renew"])
        self.assertEqual("renew", charging["charging"][0]["purpose"])
        self.assertEqual("confirming", charging["charging"][0]["status"])
        self.assertIn("charged this once", charging["notice"])
        defaults = settings["get"]["responses"]["200"]["content"]["application/json"]["examples"]["defaults"]["value"]
        self.assertEqual([], defaults["charging"])

    def test_gamma_purchases_document_outcome_unknown_after_a_lost_commit(self):
        # server controller/gamma_controller.go gammaPurchaseStart.issue: a
        # purchase whose commit reply was lost reads whether it committed, and
        # answers idempotency_outcome_unknown itself, with a key or without
        # one, when it cannot
        paths = self.spec["paths"]
        for path in ("/pay/gamma/intent", "/pay/gift/gamma-intent"):
            with self.subTest(path=path):
                post = paths[path]["post"]
                description = " ".join(post["description"].split())
                self.assertIn("the request reads whether", description)
                self.assertIn("409 `idempotency_outcome_unknown`", description)
                self.assertIn("with a key or without one", description)
                self.assertEqual(
                    "#/components/responses/IdempotencyConflict",
                    post["responses"]["409"]["$ref"],
                )
        key = " ".join(self.spec["components"]["parameters"]["IdempotencyKey"]["description"].split())
        self.assertIn("answers it only when the database's reply to its own commit was lost", key)

    def test_sn_artifact_documents_the_final_404(self):
        # server api/handlers/sn_handlers.go SnArtifact: a hash the store holds
        # no payout artifact under is 404, not 502. The v1 carry sweep's root
        # commits its sweep record's hash, a ledger object, and the sdk's
        # claim reader takes the 404 as final for the hash
        responses = self.spec["paths"]["/sn/artifact"]["get"]["responses"]
        not_found = " ".join(responses["404"]["description"].split())
        self.assertIn("No payout artifact is stored under this hash", not_found)
        self.assertIn("final for the hash", not_found)
        self.assertIn("`/sn/ledger/object`", not_found)
        self.assertIn("failed to answer", responses["502"]["description"])
        self.assertIn("404", self.spec["paths"]["/sn/ledger/object"]["get"]["responses"])

    def test_dpop_proofs_are_per_call_headers(self):
        # Turning a proof into an operation argument shifts the existing
        # SDK methods' options and body arguments.
        paths = self.spec["paths"]
        shared = self.spec["components"]["parameters"]["Dpop"]
        for path, method in (("/auth/refresh", "get"), ("/network/auth-client", "post")):
            self.assertIn(
                {"$ref": "#/components/parameters/Dpop"},
                paths[path][method]["parameters"],
                path,
            )
        exchange = paths["/oauth/token"]["post"]["parameters"]
        inline = [p for p in exchange if p.get("name") == "DPoP"]
        self.assertEqual(1, len(inline))
        for proof in (shared, inline[0]):
            self.assertEqual("DPoP", proof["name"])
            self.assertEqual("header", proof["in"])
            self.assertIs(False, proof["required"])
            self.assertIs(True, proof["x-request-option"])

    def test_auth_verify_takes_an_optional_bearer(self):
        # server model.AuthVerify: a signed-in caller verifying a sign-in
        # method of its own network renews its own session when it sends its
        # network token, so the generated clients must send it when they
        # have one; any other caller is served signed out
        verify = self.spec["paths"]["/auth/verify"]["post"]
        self.assertEqual([{}, {"BearerAuth": []}], verify["security"])
        description = " ".join(verify["description"].split())
        self.assertIn("renews the caller's own session", description)
        self.assertIn("leaves the code unused", description)
        self.assertIn("never refused here", description)

    def test_adopt_routes_take_the_adopt_secret(self):
        # server model/device_association_model.go: adopt-status, like
        # confirm-adopt and remove-adopt-code, answers only with the
        # adopt_secret create-adopt-code returned; a missing or wrong one
        # gets "Invalid adopt code."
        schemas = self.spec["components"]["schemas"]
        for name in (
            "DeviceAdoptStatusArgs",
            "DeviceConfirmAdoptArgs",
            "DeviceRemoveAdoptCodeArgs",
        ):
            with self.subTest(schema=name):
                args = schemas[name]
                self.assertIn("adopt_code", args["required"])
                self.assertIn("adopt_secret", args["required"])
                self.assertEqual("string", args["properties"]["adopt_secret"]["type"])
        status = self.spec["paths"]["/device/adopt-status"]["post"]
        self.assertEqual(
            "#/components/schemas/DeviceAdoptStatusArgs",
            status["requestBody"]["content"]["application/json"]["schema"]["$ref"],
        )
        description = " ".join(status["description"].split())
        self.assertIn("adopt_secret", description)
        self.assertIn('"Invalid adopt code."', description)

    def test_hosted_proxy_residential_lock_and_strict_mode(self):
        # server model/proxy_exit_class_model.go and the unique-exit strict
        # mode: the values the server enforces, and nothing else
        schemas = self.spec["components"]["schemas"]
        proxy_config = schemas["AuthNetworkClientArgs"]["properties"]["proxy_config"]["properties"]

        def consts(node):
            return [option["const"] for option in node["oneOf"]]

        self.assertEqual(["residential"], consts(proxy_config["exit_class"]))
        self.assertEqual(["auto", "manual", "strict"], consts(proxy_config["unique_exit_replace"]))
        self.assertEqual("array", proxy_config["exit_location_ids"]["type"])
        exit_properties = schemas["ProxyExit"]["properties"]
        self.assertEqual(["auto", "manual", "strict"], consts(exit_properties["replace_mode"]))
        self.assertIn("exit_class", exit_properties)
        reason = " ".join(exit_properties["state_reason"]["description"].split())
        self.assertIn("`exit_class`", reason)
        self.assertIn("`ip_changed`", reason)
        # server model.proxyExitApiState: a strict exit reads pending before
        # its first confirm, and replacing from the moment it is marked
        # failing
        self.assertEqual(["assigned", "replacing", "no_supply", "pending"], consts(exit_properties["state"]))
        state = " ".join(exit_properties["state"]["description"].split())
        self.assertIn("`pending`, for a `strict` proxy only", state)
        self.assertIn("from the moment its exit is marked failing", state)
        self.assertEqual(["residential"], consts(schemas["FindProviders2Args"]["properties"]["exit_class"]))
        error = schemas["AuthNetworkClientResult"]["properties"]["error"]["properties"]
        self.assertEqual("boolean", error["no_residential_supply"]["type"])
        description = " ".join(self.spec["paths"]["/network/auth-client"]["post"]["description"].split())
        self.assertIn("Residential-only exits are a UR Pro feature.", description)
        self.assertIn('unique_exit_replace must be "auto", "manual" or "strict".', description)

    def test_strict_mode_is_described_by_its_checks(self):
        # server proxy/proxy_unique_exit.go: a strict proxy acts on its
        # checks, so traffic can leave from a new address until a check finds
        # it, and through the old exit until the proxy follows a rotate. The
        # text said that it never sends traffic through another IP, and that
        # it carries traffic only while its exit reads assigned.
        #
        # Since 2026-12-04 (owner: "Fix the wording, then check more often")
        # the device checks at every poll while the proxy is in use, and once
        # a minute after 10 minutes without traffic (model
        # UniqueExitSettings: StrictConfirmInterval 15 s,
        # StrictQuietConfirmInterval 60 s, StrictInUseWindow 10 minutes). A
        # poll comes 15 s plus up to a quarter of that after the last one
        # ends, and the first traffic of a quiet proxy makes the next poll
        # check. A held exit reopens only when the reason it was held for has
        # cleared (model strictProxyExitFailure).
        schemas = self.spec["components"]["schemas"]
        proxy_config = schemas["AuthNetworkClientArgs"]["properties"]["proxy_config"]["properties"]

        def description(node):
            return " ".join(node["description"].split())

        replace = description(proxy_config["unique_exit_replace"])
        # the owner's sentences of 2026-12-04, with the new intervals
        self.assertIn(
            "Strict mode checks the exit's address with a request through the "
            "proxy's own tunnel: every 15 to 20 seconds while the proxy carries "
            "traffic, and once a minute after 10 minutes without traffic. When "
            "traffic starts again, the next check comes within about 20 "
            "seconds. If a check finds a new address or no answer, the proxy "
            "stops carrying traffic. Until that check, traffic can leave from "
            "the new address: up to about 20 seconds, or longer if the exit is "
            "slow to answer.",
            replace,
        )
        self.assertIn(
            "It starts again on its own only once the reason it stopped has "
            "cleared and a check finds the same address. Only rotate-exit "
            "moves it to a new address.",
            replace,
        )
        self.assertIn("which can take much longer", replace)
        self.assertIn(
            "After rotate-exit the old exit can still carry traffic until the "
            "proxy follows, within about 20 seconds.",
            replace,
        )
        rotate = description(self.spec["paths"]["/network/proxy/rotate-exit"]["post"])
        self.assertIn(
            "The proxy follows within about 20 seconds, and until then the old "
            "exit can still carry its traffic.",
            rotate,
        )
        state = description(schemas["ProxyExit"]["properties"]["state"])
        self.assertIn("after a rotate the old exit can still carry traffic for up to about 20 seconds", state)
        self.assertIn("only once the reason has cleared and its exit answers again", state)
        self.assertIn("The proxy follows its state within about 20 seconds", state)
        exit_class = description(proxy_config["exit_class"])
        self.assertIn("A held `manual` exit keeps carrying traffic until you rotate it.", exit_class)
        for text in (replace, rotate, state, exit_class):
            for claim in (
                "never sends",
                "only while",
                "fails closed",
                "never a fallback",
                # the intervals before 2026-12-04
                "about once a minute",
                "within a minute or two",
                "every minute",
                "for a few seconds",
            ):
                self.assertNotIn(claim, text)

    def test_auto_mode_says_when_the_sweep_moves_a_proxy(self):
        # server model.SweepProxyExits: only the sweep moves an auto proxy. It
        # runs every 30 s and walks part of the live exits each run, so one
        # pass over all of them takes about 30 minutes on Main (median 32
        # minutes on the day before 2026-12-04). A failed verdict or a
        # collision is replaced at the first pass that finds it. An offline
        # or unreachable exit is first marked failing, and a later pass
        # replaces it once ReplacementGrace (120 s) has passed since the mark,
        # if it is still failing; one that recovered is cleared. The text said
        # a provider offline for more than 120 seconds was moved, and the last
        # two reasons at once.
        schemas = self.spec["components"]["schemas"]
        proxy_config = schemas["AuthNetworkClientArgs"]["properties"]["proxy_config"]["properties"]
        replace = " ".join(proxy_config["unique_exit_replace"]["description"].split())
        self.assertIn("The move is not immediate.", replace)
        self.assertIn(
            "A regular pass over every unique exit finds failures and makes the "
            "moves, and one pass takes about 30 minutes today.",
            replace,
        )
        self.assertIn(
            "A failed quality check or a shared exit is moved at the first pass "
            "that finds it. An exit that is offline or not answering is first "
            "marked as failing. A later pass, at least 120 seconds after that, "
            "moves it if it is still failing. If it has recovered, the proxy "
            "keeps it. So a move usually comes within an hour of the failure.",
            replace,
        )
        for claim in ("offline for more than 120 seconds", "at once"):
            self.assertNotIn(claim, replace)

    def test_strict_held_exit_keeps_its_slot_for_a_day(self):
        # server 5c05bf51a (model proxyExitSlotCountsSql,
        # UniqueExitSettings.StrictHeldReserve, owner decision 2026-12-13): a
        # strict proxy's held exit that its device had confirmed counts toward
        # its provider's 3 slots for 24 hours from when it went down
        # (failing_since), so other networks' draws cannot fill the provider
        # and the same address can reopen. Past the day it takes no slot, and
        # it reopens only if its address answers while the provider has a slot
        # free. Before, a held exit took no slot, and the text did not say.
        schemas = self.spec["components"]["schemas"]
        proxy_config = schemas["AuthNetworkClientArgs"]["properties"]["proxy_config"]["properties"]

        def description(node):
            return " ".join(node["description"].split())

        state = description(schemas["ProxyExit"]["properties"]["state"])
        self.assertIn(
            "While a `strict` proxy's confirmed exit is down, the proxy keeps "
            "its slot on that exit (a provider serves at most 3 unique-exit "
            "proxies) for up to 24 hours from when the exit was marked "
            "failing, so no other proxy can take the slot and the same IP can "
            "reopen. After that the slot is released: the proxy goes back to "
            "`assigned` only if the exit still has a slot free when it answers "
            "again.",
            state,
        )
        replace = description(proxy_config["unique_exit_replace"])
        self.assertIn(
            "While its confirmed exit is down, the proxy keeps its slot on that "
            "exit for up to 24 hours from when it went down, so no other proxy "
            "can take the slot and the same IP can start again. After that the "
            "slot is released, and the proxy starts again only if the exit "
            "still has a slot free.",
            replace,
        )
        # the slot count the text names is the provider cap unique_exit states
        self.assertIn(
            "Each provider serves at most 3 unique-exit proxies across all networks",
            description(proxy_config["unique_exit"]),
        )

    def test_unlocked_unique_exits_prefer_non_residential_exits(self):
        # server 338de64a0 (model drawUniqueExitCandidates, owner decision
        # 2026-12-13): a unique exit drawn without exit_class, a hosted
        # proxy's or a device's own, takes the exits the residential lock
        # admits last, and a residential one only when too few others
        # qualify. Before, the text said only that any exit was allowed.
        schemas = self.spec["components"]["schemas"]
        proxy_config = schemas["AuthNetworkClientArgs"]["properties"]["proxy_config"]["properties"]

        def description(node):
            return " ".join(node["description"].split())

        self.assertIn(
            "Absent allows any exit, but a `unique_exit` proxy then prefers "
            "exits that are not residential and takes a residential one only "
            "when no other exit is available.",
            description(proxy_config["exit_class"]),
        )
        self.assertIn(
            "Absent, the exit is drawn from providers that are not residential "
            "first, and is a residential one only when no other exit is "
            "available.",
            description(schemas["ClientExitArgs"]["properties"]["exit_class"]),
        )

    def test_find_providers2_refuses_exit_class_as_auth_client_does(self):
        # server api/handlers findProviders2WithExitClassGate and
        # model.FindProviders2ExitClassRefusal: a caller not on UR Pro gets a
        # 200 with error.upgrade_required and no providers, the shape
        # auth-client refuses a Pro feature in, and only a request with
        # exit_class reads the credential, so the route stays public
        schemas = self.spec["components"]["schemas"]
        error = schemas["FindProviders2Result"]["properties"]["error"]
        self.assertEqual(["message"], error["required"])
        self.assertEqual("boolean", error["properties"]["upgrade_required"]["type"])
        self.assertEqual("string", error["properties"]["message"]["type"])
        find = self.spec["paths"]["/network/find-providers2"]["post"]
        self.assertEqual([], find["security"])
        description = " ".join(find["description"].split())
        self.assertIn("answered for the caller its `Authorization` header names", description)
        self.assertIn("No other request reads a credential.", description)
        self.assertIn("Residential-only exits are a UR Pro feature. Upgrade to UR Pro to use exit_class.", description)
        self.assertIn("A credential that does not verify is a 401", description)

    def test_find_providers2_answers_every_request_from_modern_providers(self):
        # server d2665177b (model.FindProviders2ForLookup): the platform sets
        # require_modern_provider on every lookup it answers, whatever the
        # request sent, so an unset field no longer keeps the
        # capability-blind answer the spec described. A named device of the
        # caller's own network is answered without the requirement only on a
        # lookup that has a caller (model readFindProviders2NamedModern): a
        # hosted proxy's, or an exit_class request, the one request the http
        # route authenticates. Strict post-quantum identity still reads the
        # request's own field (findProviders2RequestedModernProvider).
        schemas = self.spec["components"]["schemas"]

        def description(node):
            return " ".join(node["description"].split())

        find = description(self.spec["paths"]["/network/find-providers2"]["post"])
        self.assertIn(
            "Every request is answered from modern providers only, in every "
            "draw, whether or not it sets `require_modern_provider`",
            find,
        )
        args = schemas["FindProviders2Args"]["properties"]
        modern = description(args["require_modern_provider"])
        self.assertIn(
            "The platform applies this to every request it answers, whether or "
            "not the request sets it: unset, the answer is the same modern "
            "providers, never a capability-blind one.",
            modern,
        )
        self.assertIn(
            "is answered without the requirement on a request answered for a "
            "caller: a hosted proxy's discovery, or a request with "
            "`exit_class` and an `Authorization` header.",
            modern,
        )
        self.assertIn(
            "unset, the answer is still modern providers only, never "
            "capability-blind.",
            description(args["post_quantum_encryption"]),
        )
        self.assertIn(
            "The platform's own requirement of modern providers on every "
            "request does not count",
            description(args["require_post_quantum_identity"]),
        )
        for name in ("post_quantum_encryption", "require_modern_provider"):
            with self.subTest(field=name):
                self.assertNotIn("keeps the capability-blind answer", description(args[name]))
        locations = description(schemas["FindLocationsArgs"]["properties"]["require_modern_provider"])
        self.assertIn(
            "the providers `/network/find-providers2` draws from: it answers "
            "every request from modern providers only",
            locations,
        )
        self.assertIn(
            "it answers every request from modern providers only",
            description(self.spec["paths"]["/network/find-provider-locations"]["post"]),
        )

    def test_verify_evidence_indexes_need_sign_in(self):
        # server api/handlers/verify_handlers.go: the operator's monitor or an
        # admitted validator; originals for the monitor only
        paths = self.spec["paths"]
        schemes = self.spec["components"]["securitySchemes"]
        self.assertEqual("X-UR-Validator-Class", schemes["ValidatorClass"]["name"])
        self.assertEqual("header", schemes["ValidatorClass"]["in"])
        for path in ("/verify/stats", "/verify/proofs"):
            with self.subTest(path=path):
                operation = paths[path]["get"]
                self.assertEqual(
                    [{"OperatorSecret": []}, {"BearerAuth": [], "ValidatorClass": []}],
                    operation["security"],
                )
                self.assertIn("401", operation["responses"])
        proofs = paths["/verify/proofs"]["get"]
        self.assertIn("403", proofs["responses"])
        self.assertIn("originals", [parameter["name"] for parameter in proofs["parameters"]])

    def test_wallet_histories_need_sign_in(self):
        # server api/handlers/sn_wallet_history_readers.go: the operator's
        # monitor or an admitted validator (owner decision 53, 2026-12-12)
        paths = self.spec["paths"]
        for path in (
            "/sn/wallet/consent/history",
            "/sn/wallet/network-consent/history",
            "/sn/wallet/hotkey-consent/history",
            "/sn/wallet/hotkey-delegation/history",
        ):
            with self.subTest(path=path):
                operation = paths[path]["post"]
                self.assertEqual(
                    [{"OperatorSecret": []}, {"BearerAuth": [], "ValidatorClass": []}],
                    operation["security"],
                )
                self.assertIn("401", operation["responses"])
                self.assertIn("503", operation["responses"])
                self.assertIn("private, no-store", " ".join(operation["description"].split()))
                self.assertNotIn("no authentication", operation["description"].lower())

    def test_attempt_artifact_reads_sign_in(self):
        # server api/handlers/sn_attempt_artifact_readers.go: the operator's
        # monitor or an admitted validator once st.yml closes the reads
        # (owner decision 51, 2026-12-12)
        operations = self.spec["paths"]["/sn/attempt-artifact"]
        for method in ("get", "head"):
            with self.subTest(method=method):
                operation = operations[method]
                self.assertEqual(
                    [{"OperatorSecret": []}, {"BearerAuth": [], "ValidatorClass": []}],
                    operation["security"],
                )
                self.assertIn("401", operation["responses"])
                description = " ".join(operation["description"].split())
                self.assertIn("private, no-store", " ".join(operations["get"]["description"].split()))
                self.assertIn("attempt_artifact_reads", " ".join(operations["get"]["description"].split()))
                self.assertNotIn("public, immutable", description)

    def test_local_references_resolve(self):
        def visit(value):
            if isinstance(value, dict):
                if "$ref" in value and value["$ref"].startswith("#/"):
                    reference = value["$ref"]
                    with self.subTest(reference=reference):
                        target = self.spec
                        for part in reference[2:].split("/"):
                            part = part.replace("~1", "/").replace("~0", "~")
                            self.assertIn(part, target)
                            target = target[part]
                for child in value.values():
                    visit(child)
            elif isinstance(value, list):
                for child in value:
                    visit(child)

        visit(self.spec)

    def test_paywall_and_purchase_attempt_events_match_the_server(self):
        # server model/onboarding_event_paywall_schema.go; the sdk's
        # client_events_paywall.go and purchase_attempt.go
        schemas = self.spec["components"]["schemas"]
        client_event = schemas["ClientEvent"]
        self.assertIn(
            {"$ref": "#/components/schemas/ClientEventPaywallShown"},
            client_event["oneOf"],
        )
        self.assertEqual(
            "#/components/schemas/ClientEventPaywallShown",
            client_event["discriminator"]["mapping"]["paywall.shown"],
        )
        paywall = schemas["ClientEventPaywallShown"]["allOf"][1]["properties"]
        self.assertEqual("paywall.shown", paywall["name"]["const"])
        self.assertEqual(["entry_point"], paywall["props"]["required"])
        self.assertEqual(
            ["entry_point", "feature", "offer"],
            sorted(paywall["props"]["properties"]),
        )
        self.assertEqual(
            [
                "onboarding_plan",
                "onboarding_offer",
                "get_pro",
                "out_of_data",
                "feature_gate",
                "payment_failed",
                "email_link",
                "other",
            ],
            schemas["PaywallEntryPoint"]["enum"],
        )
        self.assertEqual(
            ["client_limit", "proxy_protocol", "unique_exit"],
            schemas["PaywallFeature"]["enum"],
        )
        self.assertEqual("^p_[0-9a-f]{16}$", schemas["PurchaseId"]["pattern"])
        self.assertEqual(255, schemas["PurchaseStoreRef"]["maxLength"])
        for name, terminal in (
            ("ClientEventPurchaseStarted", False),
            ("ClientEventPurchaseCompleted", True),
            ("ClientEventPurchaseCancelled", False),
            ("ClientEventPurchaseFailed", True),
        ):
            with self.subTest(name=name):
                props = schemas[name]["allOf"][1]["properties"]["props"]
                self.assertEqual(["store"], props["required"])
                self.assertEqual(
                    "#/components/schemas/PurchaseId",
                    props["properties"]["purchase_id"]["$ref"],
                )
                self.assertEqual(terminal, "store_ref" in props["properties"])

    def test_card_purchase_report_names_its_invoice(self):
        # server controller/subscription_verify_stripe_controller.go
        # (stripeVerifyNamingInvoice); the sdk's PurchaseReportStoreId
        result = self.spec["components"]["schemas"]["VerifyStorePurchaseResult"]
        invoice_id = result["properties"]["invoice_id"]
        self.assertEqual("string", invoice_id["type"])
        self.assertEqual("^in_[A-Za-z0-9_]+$", invoice_id["pattern"])
        self.assertEqual(255, invoice_id["maxLength"])
        self.assertNotIn("invoice_id", result["required"])
        store_ref = self.spec["components"]["schemas"]["PurchaseStoreRef"]
        self.assertIn("invoice_id", store_ref["description"])

    def test_client_events_take_the_welcome_offer_decision(self):
        # server model/onboarding_event_schema.go and the sdk's
        # client_events_exposure.go: the onboarding's welcome offer decision,
        # sent in every arm with whether this client shows the offer
        schemas = self.spec["components"]["schemas"]
        event = schemas["ClientEvent"]
        reference = "#/components/schemas/ClientEventOfferScreenEligible"
        self.assertIn({"$ref": reference}, event["oneOf"])
        self.assertEqual(reference, event["discriminator"]["mapping"]["offer.screen.eligible"])
        variant = schemas["ClientEventOfferScreenEligible"]["allOf"][1]
        self.assertEqual("offer.screen.eligible", variant["properties"]["name"]["const"])
        props = variant["properties"]["props"]
        self.assertFalse(props["additionalProperties"])
        self.assertEqual(["surface", "shows"], props["required"])
        self.assertEqual(
            {"surface", "shows", "experiment", "variant"}, set(props["properties"])
        )
        self.assertEqual(["intro_step", "final_screen"], props["properties"]["surface"]["enum"])
        self.assertEqual("boolean", props["properties"]["shows"]["type"])
        description = " ".join(self.spec["paths"]["/client/events"]["post"]["description"].split())
        self.assertIn("once per network and surface", description)
        self.assertIn("urnetwork_onboarding_client_events_total", description)

    def test_welcome_offer_is_issued_from_out_of_data(self):
        # server model/onboarding_offer_model.go OnboardingOfferSurfaceOutOfData
        # and controller/onboarding_controller.go onboardingOfferIssueSurface;
        # the sdk's OfferSurfaceOutOfData
        schemas = self.spec["components"]["schemas"]
        self.assertEqual(
            ["", "intro_step", "final_screen", "account", "out_of_data"],
            schemas["OnboardingOfferIssueArgs"]["properties"]["surface"]["enum"],
        )
        # offer.screen.shown's surface (server EventOfferSurfaces)
        self.assertEqual(
            ["intro_step", "final_screen", "email_link", "account", "out_of_data"],
            schemas["OfferSurface"]["enum"],
        )
        description = " ".join(
            self.spec["paths"]["/onboarding/offer/issue"]["post"]["description"].split()
        )
        self.assertIn("`surface: out_of_data`", description)
        self.assertIn('"Unknown surface."', description)

    def client_event_props(self, name):
        schemas = self.spec["components"]["schemas"]
        event = schemas["ClientEvent"]
        reference = event["discriminator"]["mapping"][name]
        self.assertIn({"$ref": reference}, event["oneOf"])
        variant = schemas[reference.split("/")[-1]]["allOf"]
        self.assertEqual({"$ref": "#/components/schemas/ClientEventBase"}, variant[0])
        self.assertEqual(name, variant[1]["properties"]["name"]["const"])
        props = variant[1]["properties"]["props"]
        self.assertFalse(props["additionalProperties"])
        return variant[1], props

    def test_client_events_take_the_out_of_data_upsell_and_alerts(self):
        # server model/onboarding_event_schema.go (owner 2026-12-15); the
        # sdk's client_events_out_of_data.go
        schemas = self.spec["components"]["schemas"]
        for name in ("alert.data_low.shown", "alert.pro_ending.shown"):
            with self.subTest(name=name):
                variant, props = self.client_event_props(name)
                self.assertEqual(["name"], variant["required"])
                self.assertEqual([], props["required"])
                self.assertEqual({}, props["properties"])
        for name in ("upsell.out_of_data.shown", "upsell.out_of_data.tapped"):
            with self.subTest(name=name):
                variant, props = self.client_event_props(name)
                self.assertEqual(["name", "props"], variant["required"])
                self.assertEqual(["plan", "offer"], props["required"])
                self.assertEqual({"plan", "offer"}, set(props["properties"]))
                self.assertEqual(
                    "#/components/schemas/UpsellOutOfDataPlan",
                    props["properties"]["plan"]["$ref"],
                )
                self.assertEqual(
                    "#/components/schemas/UpsellOutOfDataOffer",
                    props["properties"]["offer"]["$ref"],
                )
        self.assertEqual(["free", "pro"], schemas["UpsellOutOfDataPlan"]["enum"])
        self.assertEqual(
            ["welcome", "trial", "data"], schemas["UpsellOutOfDataOffer"]["enum"]
        )

    def test_admin_reengagement_results_include_nullable_team_answer_counts(self):
        operation = self.spec["paths"]["/admin/reengagement/results"]["get"]
        self.assertTrue(operation["x-internal"])
        self.assertEqual([{"AdminBearerAuth": []}], operation["security"])
        content = operation["responses"]["200"]["content"]["application/json"]
        schemas = self.spec["components"]["schemas"]
        self.assertEqual("#/components/schemas/ReengagementResultsPage", content["schema"]["$ref"])
        page = schemas["ReengagementResultsPage"]
        self.assertIn("min_exposures", page["required"])
        self.assertEqual("#/components/schemas/ReengagementResultsRow", page["properties"]["rows"]["items"]["$ref"])
        row = schemas["ReengagementResultsRow"]
        example = content["examples"]["page"]["value"]["rows"][0]
        for key in ("answers_bill", "answers_labs"):
            with self.subTest(key=key):
                self.assertIn(key, row["required"])
                count = row["properties"][key]
                self.assertEqual(["integer", "null"], count["type"])
                self.assertEqual(0, count["minimum"])
                self.assertIsNone(example[key])

    def test_client_events_take_the_in_app_reengagement_events(self):
        # server model/onboarding_event_schema.go (since 2026-11-30); the
        # sdk's reengage_in_app.go sends them
        cases = {
            "reengage.reminder.scheduled": (
                ["day", "fire_in_s"],
                {"experiment", "variant", "day", "fire_in_s", "permission", "enabled", "highlight"},
            ),
            "reengage.reminder.opened": (["day"], {"day", "highlight"}),
            "reengage.reminder.setting_changed": (["enabled"], {"enabled"}),
            "reengage.welcome_back.shown": ([], {"quiet_days", "highlights"}),
            "reengage.welcome_back.connect": ([], {"quiet_days"}),
            "reengage.welcome_back.dismissed": ([], {"quiet_days"}),
            "reengage.reason.submitted": (["reason"], {"reason", "surface"}),
            "reengage.auto_connect.shown": (["kind"], {"kind"}),
            "reengage.auto_connect.accepted": (["kind"], {"kind"}),
            "reengage.auto_connect.dismissed": (["kind"], {"kind"}),
            "product_updates.prompt.shown": ([], {"connected_days"}),
            "product_updates.prompt.opened": ([], {"connected_days"}),
            "product_updates.prompt.dismissed": ([], {"connected_days"}),
        }
        for name, (required, keys) in cases.items():
            with self.subTest(name=name):
                variant, props = self.client_event_props(name)
                self.assertEqual(required, props["required"])
                self.assertEqual(keys, set(props["properties"]))
                self.assertEqual(
                    ["name", "props"] if required else ["name"], variant["required"]
                )
        _, props = self.client_event_props("reengage.reminder.scheduled")
        self.assertEqual(1, props["properties"]["day"]["minimum"])
        self.assertEqual(366, props["properties"]["day"]["maximum"])
        self.assertEqual(366 * 24 * 60 * 60, props["properties"]["fire_in_s"]["maximum"])
        _, props = self.client_event_props("reengage.reason.submitted")
        self.assertEqual(
            ["stopped", "slow", "not_needed", "switched", "other"],
            props["properties"]["reason"]["enum"],
        )
        self.assertEqual(["welcome_back"], props["properties"]["surface"]["enum"])
        self.assertEqual(
            ["on_demand", "always_on", "launch_at_startup"],
            self.spec["components"]["schemas"]["ReengageAutoConnectKind"]["enum"],
        )

    def test_client_event_variants_are_all_listed(self):
        # every variant is in oneOf and in the discriminator, once: the 34
        # client events of the server's closed schema
        event = self.spec["components"]["schemas"]["ClientEvent"]
        one_of = [ref["$ref"] for ref in event["oneOf"]]
        mapping = event["discriminator"]["mapping"]
        self.assertEqual(len(one_of), len(set(one_of)))
        self.assertEqual(sorted(one_of), sorted(mapping.values()))
        self.assertEqual(34, len(mapping))

    def experimental_operations(self):
        return {
            f"{method.upper()} {path}": operation
            for path, item in self.spec["paths"].items()
            for method, operation in item.items()
            if "Experimental" in operation.get("tags", [])
        }

    def test_the_lag_dev_api_is_the_experimental_section(self):
        # The ur.io API reference files an operation tagged Experimental under
        # /docs/api/experimental, whatever its path, below the tag's text. It
        # holds the whole lag.dev API and, for now, nothing else.
        lag = {
            f"{method.upper()} {path}"
            for path, item in self.spec["paths"].items()
            for method in item
            if path.startswith("/lag/")
        }
        self.assertEqual(
            {
                "POST /lag/session",
                "GET /lag/extenders",
                "POST /lag/track",
                "POST /lag/drift-test",
                "GET /lag/drift-test",
                "POST /lag/drift-test/start",
                "POST /lag/drift-test/finish",
                "POST /lag/drift-test/result",
            },
            lag,
        )
        operations = self.experimental_operations()
        self.assertEqual(lag, set(operations))
        for name, operation in operations.items():
            with self.subTest(operation=name):
                self.assertNotIn("x-internal", operation)
                self.assertNotIn("x-status", operation)
        self.assertEqual("Experimental", self.spec["tags"][-1]["name"])
        description = self.spec["tags"][-1]["description"]
        for path in ("/lag/drift-test", "/lag/session", "/lag/extenders", "/lag/track"):
            self.assertIn(path, description)
        other = next(tag for tag in self.spec["tags"] if tag["name"] == "Other")
        self.assertNotIn("/lag", other["description"])
        # the text names every route of the section and no other section's
        named = set(re.findall(r"`(?:GET |POST )?(/[a-z][a-z/.-]*)`", description))
        self.assertEqual({"/lag/drift-test", "/lag/session", "/lag/extenders", "/lag/track"}, named)
        self.assertIn("`/oauth`", other["description"])

    def test_the_experimental_section_reads_without_our_plans(self):
        # What the section publishes, its schemas included, cites no plan
        # document or section of one, no operator command, and no client of
        # ours that nobody outside can install.
        texts = [self.spec["tags"][-1]["description"]]
        queue = list(self.experimental_operations().values())
        schemas = self.spec["components"]["schemas"]
        seen = set()
        while queue:
            node = queue.pop()
            if isinstance(node, list):
                queue.extend(node)
            elif isinstance(node, dict):
                queue.extend(node.values())
                name = node.get("$ref", "").removeprefix("#/components/schemas/")
                if name in schemas and name not in seen:
                    seen.add(name)
                    queue.append(schemas[name])
            elif isinstance(node, str):
                texts.append(node)
        self.assertIn("LagDriftCalibration", seen)
        self.assertIn("LagExtenderLocation", seen)
        for text in texts:
            for private in (r"\bPLAN\.md", r"DRIFTTEST", r"\([A-Z]\d+[,)]", r"\bV11\b", r"bringyourctl", r"X-Lag-Client", r"lagdev"):
                self.assertNotRegex(text, private)

    def test_a_track_has_no_limit_per_signing_agent(self):
        # server controller/lag_track_controller.go: Signature-Agent is an
        # unverified claim, so it marks a track automated and counts against
        # no limit of its own
        track = " ".join(self.spec["paths"]["/lag/track"]["post"]["description"].split())
        self.assertNotRegex(track, r"signing agent|per agent")
        self.assertIn("`Signature-Agent` header, is marked automated", track)
        self.assertIn("A client can start 12 tracks an hour, and one /24 IPv4 or /48 IPv6 network 60", track)


class GkmRoutesTest(unittest.TestCase):
    """The routes of sidecar DESIGN.md §10.14, and check-routes.sh's hold on them."""

    methods = {"get", "put", "post", "delete", "patch", "head"}
    expected = {
        "/gkm/key-packages": {"post"},
        "/gkm/key-packages/claim": {"post"},
        "/gkm/reader-key": {"post"},
        "/gkm/reader-key/{sidecar_id}": {"get"},
        "/gkm/reader-keys": {"post"},
        "/gkm/groups": {"post"},
        "/gkm/groups/{group_id}": {"get"},
        "/gkm/repos/{repo_id}/forms": {"get", "post"},
        "/gkm/repos/{repo_id}/forms/latest": {"get"},
        "/gkm/repos/{repo_id}/drop-key": {"get"},
        "/gkm/repos/{repo_id}/migrate": {"post"},
        "/gkm/groups/{group_id}/epochs": {"get"},
        "/gkm/groups/{group_id}/epochs/{n}": {"post"},
        "/gkm/groups/{group_id}/gen": {"get"},
        "/gkm/groups/{group_id}/gen/{g}": {"post"},
        "/gkm/groups/{group_id}/wraps/{g}": {"get"},
        "/gkm/groups/{group_id}/wraps/{g}/{c8}": {"post"},
        "/gkm/groups/{group_id}/recovery-wraps/{g}/{c8}": {"post"},
        "/gkm/groups/{group_id}/ladder": {"post"},
        "/gkm/groups/{group_id}/welcome/{n}": {"post", "head"},
        "/gkm/groups/{group_id}/group-info": {"get", "post"},
        "/gkm/groups/{group_id}/ack": {"post"},
        "/gkm/welcomes": {"get"},
        "/gkm/recovery/{member_id}/wraps": {"get", "post", "delete"},
        "/gkm/delegation-keys": {"post"},
        "/gkm/delegation-keys/{delegation_id}": {"get", "put"},
    }

    @classmethod
    def setUpClass(cls):
        cls.script = Path(__file__).with_name("check-routes.sh")
        cls.spec = load_spec()

    def operations(self, gkm):
        """The spec's operations on one side of the carve-out, as (method, path)."""
        return [
            (method, path)
            for path, item in self.spec["paths"].items()
            if path.startswith("/gkm/") == gkm
            for method in self.methods & set(item)
        ]

    def on_api(self, path):
        """Whether api serves path: it names no servers of its own, or its own name
        one of the document's."""
        own = self.spec["paths"][path].get("servers")
        if not own:
            return True
        return bool({server["url"] for server in own} & {server["url"] for server in self.spec["servers"]})

    def table(self):
        """gkmservice's routes.go, holding every documented route."""
        lines = [f'\t"{method.upper()} {path}",' for method, path in self.operations(True)]
        return "\n".join(["var routes = []string{", *lines, "}"])

    def table_without(self, route):
        """table() less one "METHOD /path" route."""
        table = self.table()
        line = f'\t"{route}",\n'
        self.assertIn(line, table)
        return table.replace(line, "")

    def unplanned(self, method, path):
        """bringyour.yml's text with one operation's planned mark lifted, as the
        task that serves it lifts it."""
        text = Path(__file__).with_name("bringyour.yml").read_text()
        start = text.index(f"\n  {path}:\n")
        end = text.index("\n  /", start + 1)
        operation = text.index(f"\n    {method}:\n", start, end)
        mark = "\n      x-status: planned\n"
        at = text.index(mark, operation, end)
        return text[:at] + text[at + len(mark) - 1 :]

    def check_routes(self, table=None, api_routes=(), spec=None, symlinked=False, competition=None):
        """check-routes.sh on a fixture beside a routes.go of table, or none, whose
        api serves the rest of the spec and api_routes. A spec given is the
        bringyour.yml the script reads in place of this one. A symlinked server
        links to a checkout elsewhere, as a track's does, its siblings still
        beside the link, and competition is the sn/api/competition.yml there."""
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        root = Path(directory.name)
        script = self.script
        if spec is not None:
            (root / "connect/api").mkdir(parents=True)
            script = root / "connect/api" / self.script.name
            shutil.copy(self.script, script)
            (root / "connect/api/bringyour.yml").write_text(spec)
        server = root / "checkout/server" if symlinked else root / "server"
        (server / "api").mkdir(parents=True)
        if symlinked:
            (root / "server").symlink_to(server, target_is_directory=True)
        registered = [
            (method.upper(), re.sub(r"{[^}]*}", "([^/]+)", path))
            for method, path in self.operations(False)
            if self.on_api(path)
        ]
        (server / "api/api.go").write_text(
            "\n".join(
                f'router.NewRoute("{method}", "{path}", handler)'
                for method, path in [*registered, *api_routes]
            )
        )
        if table is not None:
            (root / "sidecar/gkmservice").mkdir(parents=True)
            (root / "sidecar/gkmservice/routes.go").write_text(table)
        if competition is not None:
            (root / "sn/api").mkdir(parents=True)
            (root / "sn/api/competition.yml").write_text(competition)
        return subprocess.run(
            ["zsh", str(script), "--source-only", str(root / "server")], capture_output=True, text=True
        )

    def test_every_route_is_documented_on_gkms_own_host(self):
        paths = {path: item for path, item in self.spec["paths"].items() if path.startswith("/gkm/")}
        self.assertEqual(set(self.expected), set(paths))
        api_host = urlparse(self.spec["servers"][0]["url"]).hostname
        gkm_host = "gkm." + api_host.split(".", 1)[1]
        for path, want in self.expected.items():
            with self.subTest(path=path):
                item = paths[path]
                self.assertEqual(want, self.methods & set(item))
                self.assertEqual(gkm_host, urlparse(item["servers"][0]["url"]).hostname)
                for method in want:
                    operation = item[method]
                    self.assertTrue(operation["x-internal"])
                    self.assertEqual([{"ServiceTokenAuth": []}], operation["security"])

    def test_every_body_is_binary(self):
        # the messages of sidecar's protocol/gkm.proto, which a schema here would restate
        for method, path in self.operations(True):
            operation = self.spec["paths"][path][method]
            with self.subTest(path=path, method=method):
                bodies = [operation.get("requestBody", {}), *operation["responses"].values()]
                for body in bodies:
                    self.assertLessEqual(set(body.get("content", {})), {"application/octet-stream"})

    def description(self, method, path):
        """An operation's description on one line."""
        return " ".join(self.spec["paths"][path][method]["description"].split())

    def test_only_drop_key_takes_a_deposit_only_token(self):
        # QD-177: a token whose only repo scopes are deposit reaches GET drop-key
        # and nothing else at gkm, so every other route asks for r, rw or admin
        for method, path in self.operations(True):
            description = self.description(method, path)
            with self.subTest(path=path, method=method):
                if (method, path) == ("get", "/gkm/repos/{repo_id}/drop-key"):
                    self.assertIn("`deposit`", description)
                else:
                    self.assertNotIn("`deposit`", description)
                    self.assertRegex(description, r"`(r|rw|admin)`")

    def test_ordinary_and_frozen_group_form_reads(self):
        paths = self.spec["paths"]
        ordinary = paths["/gkm/repos/{repo_id}/forms"]["get"]
        query = {p["name"]: p for p in ordinary["parameters"] if p["in"] == "query"}
        self.assertFalse(query["latest"]["required"])
        self.assertEqual({"type": "string", "const": "1"}, query["latest"]["schema"])
        self.assertIn("400", ordinary["responses"])
        self.assertIn("GkmFormsReply", ordinary["description"])
        frozen = paths["/gkm/repos/{repo_id}/forms/latest"]["get"]
        self.assertIn("404", frozen["responses"])
        self.assertIn("unfinished re-form", frozen["responses"]["503"]["description"])
        self.assertIn("signed GroupForm", frozen["responses"]["200"]["description"])

    def test_a_reform_files_its_epoch_zero_with_its_form(self):
        # 10.6's checks: a re-form writes the GroupForm, epoch 0, ladder and first
        # wraps. Only the forms route can carry that epoch 0: POST /gkm/groups is
        # creation's, and an epoch POST needs the epoch before it
        description = self.description("post", "/gkm/repos/{repo_id}/forms")
        self.assertTrue(description.startswith("A `GkmGroupReformRequest`"), description)
        self.assertIn("epoch 0", description)

    def test_a_deleted_reseed_takes_the_form_and_the_ladder(self):
        # 10.8: a repo re-seeded as deleted takes only its GroupForm, with its
        # epoch 0 and ladder. QD-074 opens the ladder to every re-form, a stalled
        # group's and an IANA renumbering's too, and to that one in re-seed mode
        taking = {
            (method, path)
            for method, path in self.operations(True)
            if "re-seeded as deleted" in self.description(method, path)
        }
        self.assertEqual(
            {("post", "/gkm/repos/{repo_id}/forms"), ("post", "/gkm/groups/{group_id}/ladder")}, taking
        )
        self.assertIn("Open to every re-form", self.description("post", "/gkm/groups/{group_id}/ladder"))

    def test_a_recovery_wraps_412_names_its_unsigned_winner(self):
        # QD-468: a RecoveryWrap is unsigned, bare enc || ct, so the winner its
        # 412 carries cannot be the wraps route's Signed delivery
        responses = self.spec["paths"]["/gkm/groups/{group_id}/recovery-wraps/{g}/{c8}"]["post"]["responses"]
        self.assertIn("bare ciphertext", responses["200"]["description"])

    def test_statuses_are_the_designs(self):
        # a wrap's own 201, 412 and 409 ride its batch's 200, a claim in a
        # group a re-form closed answers 409 (QD-1186), and gkm answers 503
        # with Retry-After when it cannot answer now (§19.11)
        for path, want in {
            "/gkm/groups/{group_id}/epochs/{n}": {"200", "403", "409", "429", "503"},
            "/gkm/groups/{group_id}/gen/{g}": {"201", "403", "409", "412", "429", "503"},
            "/gkm/groups/{group_id}/wraps/{g}/{c8}": {"200", "403", "429", "503"},
            "/gkm/groups/{group_id}/recovery-wraps/{g}/{c8}": {"200", "400", "403", "429", "503"},
        }.items():
            with self.subTest(path=path):
                self.assertEqual(want, set(self.spec["paths"][path]["post"]["responses"]))

    def test_a_conflict_carries_the_winner(self):
        for path, status in (
            ("/gkm/groups/{group_id}/epochs/{n}", "409"),
            ("/gkm/groups/{group_id}/gen/{g}", "412"),
        ):
            with self.subTest(path=path):
                response = self.spec["paths"][path]["post"]["responses"][status]
                self.assertIn("application/octet-stream", response["content"])

    def test_a_closed_group_answers_with_its_closing_marker(self):
        # QD-1186: once a re-form's closing marker stands in the group it
        # re-forms, a claim or a commit there answers 409 with the marker, the
        # re-form's GroupForm, as another re-form does, and each delivery or
        # recovery wrap that stands answers 409 in its batch's 200. QD-1187: a
        # re-form whose group a claim moved past answers 409 with that
        # generation's GenRotate
        def response(path, status):
            response = self.spec["paths"][path]["post"]["responses"][status]
            return response, " ".join(response["description"].split())

        for path in (
            "/gkm/groups/{group_id}/gen/{g}",
            "/gkm/groups/{group_id}/epochs/{n}",
            "/gkm/repos/{repo_id}/forms",
        ):
            with self.subTest(path=path):
                conflict, description = response(path, "409")
                self.assertIn("application/octet-stream", conflict["content"])
                self.assertIn("`Signed` `GroupForm`", description)
        _, description = response("/gkm/repos/{repo_id}/forms", "409")
        self.assertIn("`Signed` `GenRotate` of the generation past the form's", description)
        for path in (
            "/gkm/groups/{group_id}/wraps/{g}/{c8}",
            "/gkm/groups/{group_id}/recovery-wraps/{g}/{c8}",
        ):
            with self.subTest(path=path):
                _, description = response(path, "200")
                self.assertIn("a re-form closed", description)
                self.assertIn("409 with no winner", description)

    def unavailable(self, method, path):
        """An operation's 503 and its description on one line."""
        response = self.spec["paths"][path][method]["responses"]["503"]
        return response, " ".join(response["description"].split())

    def test_every_route_answers_503_with_retry_after(self):
        # gkmservice's guard answers 503 on every route when the gate is closed,
        # gkm drains, or a token, state or store cannot be told, with no body
        # and Retry-After: the gate's reread interval while it is closed, else
        # UnavailableRetryAfter
        retry_after = {"Retry-After": {"$ref": "#/components/headers/GkmRetryAfter"}}
        for method, path in self.operations(True):
            with self.subTest(path=path, method=method):
                response, description = self.unavailable(method, path)
                self.assertNotIn("content", response)
                self.assertEqual(retry_after, response["headers"])
                self.assertTrue(description.startswith("gkm cannot answer"), description)
                self.assertIn("its gate is closed to the token's network", description)
                self.assertIn("No body.", description)
        header = self.spec["components"]["headers"]["GkmRetryAfter"]
        self.assertTrue(header["required"])
        self.assertEqual({"type": "integer", "minimum": 1}, header["schema"])
        description = " ".join(header["description"].split())
        self.assertIn("60, the interval at which gkm reads its gate again", description)
        self.assertIn("else 1", description)

    def test_a_routes_503_names_what_its_handler_adds(self):
        # the gate also closes to writes, which are every route but a GET, a HEAD
        # and the two batched reads (gkmservice's routes.go); a batch that cannot
        # be judged is refused whole before any of it is written, while a budget
        # refusal answers its items; HEAD welcome never turns a store fault into
        # the 404 that removes a joiner; and a statement's auth pin the state has
        # not reached yet waits rather than being refused
        batched_reads = {("post", "/gkm/reader-keys"), ("post", "/gkm/delegation-keys")}
        for method, path in self.operations(True):
            with self.subTest(path=path, method=method):
                _, description = self.unavailable(method, path)
                write = method not in ("get", "head") and (method, path) not in batched_reads
                self.assertEqual(write, "or to writes" in description)
        for path in (
            "/gkm/groups/{group_id}/wraps/{g}/{c8}",
            "/gkm/groups/{group_id}/recovery-wraps/{g}/{c8}",
        ):
            with self.subTest(path=path):
                _, description = self.unavailable("post", path)
                self.assertIn("cannot answer the batch now, and writes none of it", description)
                self.assertIn("0 or 429 instead", description)
                self.assertNotIn("the write budget cannot admit the write", description)
        _, description = self.unavailable("head", "/gkm/groups/{group_id}/welcome/{n}")
        self.assertIn("never a 404", description)
        for path in (
            "/gkm/groups",
            "/gkm/repos/{repo_id}/forms",
            "/gkm/groups/{group_id}/epochs/{n}",
            "/gkm/groups/{group_id}/gen/{g}",
        ):
            with self.subTest(path=path):
                _, description = self.unavailable("post", path)
                self.assertIn("auth pin", description)
                self.assertIn("the state has not reached yet", description)

    def test_a_resent_reform_whose_closing_was_taken_over_answers_503(self):
        # QD-1188: another re-form voids a closing stalled 10 minutes, then takes
        # the marker; the stalled form, resent in between, finds its closing
        # void, no generation past its form and no marker yet, and answers 503,
        # so a later resend finds the 409 with the marker that took over
        _, description = self.unavailable("post", "/gkm/repos/{repo_id}/forms")
        self.assertIn("voided its closing as stalled but before that one took the marker", description)
        self.assertIn("a later resend finds the 409 with the marker that took over", description)
        self.assertIn("under each of the 4 times gkm writes it", description)

    def test_check_routes_says_when_it_could_not_read_the_table(self):
        result = self.check_routes()
        self.assertEqual(0, result.returncode, result.stderr)
        self.assertIn("NOT CHECKED", result.stdout)

    def test_check_routes_passes_a_whole_table(self):
        result = self.check_routes(self.table())
        self.assertEqual(0, result.returncode, result.stderr)
        self.assertNotIn("NOT CHECKED (no", result.stdout.split("ok:")[0])
        count = len(self.operations(True))
        self.assertIn(f"gkm: {count} routes in gkmservice's table, {count} documented", result.stdout)

    def test_check_routes_lets_a_planned_route_wait(self):
        # gkmservice's table grows a task at a time, as api's does
        result = self.check_routes(self.table_without("POST /gkm/groups/{group_id}/ack"))
        self.assertEqual(0, result.returncode, result.stderr)
        count = len(self.operations(True))
        self.assertIn(f"gkm: {count - 1} routes in gkmservice's table, {count} documented", result.stdout)

    def test_check_routes_refuses_a_served_route_the_table_lacks(self):
        result = self.check_routes(
            self.table_without("POST /gkm/groups/{group_id}/ack"),
            spec=self.unplanned("post", "/gkm/groups/{group_id}/ack"),
        )
        self.assertEqual(1, result.returncode)
        self.assertIn("in bringyour.yml but NOT in gkmservice's route table", result.stderr)
        self.assertIn("POST /gkm/groups/*/ack", result.stderr)

    def test_check_routes_refuses_a_table_route_the_spec_lacks(self):
        table = self.table().removesuffix("}") + '\t"GET /gkm/undocumented",\n}'
        result = self.check_routes(table)
        self.assertEqual(1, result.returncode)
        self.assertIn("in gkmservice's route table but NOT in bringyour.yml", result.stderr)
        self.assertIn("GET /gkm/undocumented", result.stderr)
        self.assertNotIn("in bringyour.yml but NOT in gkmservice's route table", result.stderr)

    def test_check_routes_refuses_a_table_it_cannot_read(self):
        # a table in another shape must not pass by naming no route
        result = self.check_routes("var routes = []route{}")
        self.assertEqual(1, result.returncode)
        self.assertIn("gkmservice's route table names no route", result.stderr)

    def test_check_routes_reads_the_table_beside_a_symlinked_server(self):
        # a track's server links to the main checkout, and the track's own sidecar
        # sits beside the link, not beside its target
        result = self.check_routes("var routes = []route{}", symlinked=True)
        self.assertEqual(1, result.returncode, result.stdout)
        self.assertIn("gkmservice's route table names no route", result.stderr)
        result = self.check_routes(self.table(), symlinked=True)
        self.assertEqual(0, result.returncode, result.stderr)
        count = len(self.operations(True))
        self.assertIn(f"gkm: {count} routes in gkmservice's table, {count} documented", result.stdout)

    def test_check_routes_reads_competition_beside_a_symlinked_server(self):
        # the same lookup finds sn/api/competition.yml
        competition = "paths:\n  /competition/info:\n    get:\n      summary: Read\n"
        result = self.check_routes(self.table(), symlinked=True, competition=competition)
        self.assertEqual(1, result.returncode, result.stdout)
        self.assertIn("in sn/api/competition.yml but NOT registered", result.stderr)
        self.assertIn("GET /competition/info", result.stderr)

    def test_check_routes_refuses_a_gkm_route_api_registers(self):
        result = self.check_routes(self.table(), api_routes=[("GET", "/gkm/welcomes")])
        self.assertEqual(1, result.returncode)
        self.assertIn("registered by api but served by gkm", result.stderr)
        self.assertIn("GET /gkm/welcomes", result.stderr)

    def test_check_routes_leaves_other_hosts_routes_to_them(self):
        # evs's and sockets' paths name servers of their own: api serves none of
        # them, and a route evs serves, out of the planned list, is not one api
        # lacks
        other = [(method, path) for method, path in self.operations(False) if not self.on_api(path)]
        self.assertTrue(any(path.startswith("/evs/") for _, path in other))
        self.assertTrue(any(path.startswith("/socket/") for _, path in other))
        served = [(method, path) for method, path in other if "x-status" not in self.spec["paths"][path][method]]
        self.assertTrue(served)
        result = self.check_routes(self.table())
        self.assertEqual(0, result.returncode, result.stderr)
        self.assertIn(f"other hosts: {len(other)} documented operations", result.stdout)

    def test_check_routes_refuses_an_other_hosts_route_api_registers(self):
        result = self.check_routes(self.table(), api_routes=[("PUT", "/evs/v1/repos/([^/]+)")])
        self.assertEqual(1, result.returncode)
        self.assertIn("registered by api but served on another host", result.stderr)
        self.assertIn("PUT /evs/v1/repos/*", result.stderr)
        self.assertNotIn("registered but NOT in bringyour.yml", result.stderr)

    def test_check_routes_holds_a_path_whose_servers_name_api(self):
        # a path whose own servers name one of api's hosts is still api's
        text = Path(__file__).with_name("bringyour.yml").read_text()
        at = text.index("\n  /evs/v1/repos/{repo_id}:\n")
        extra = (
            "\n  /network/v4-only:\n"
            "    servers:\n"
            f"      - url: {self.spec['servers'][1]['url']}\n"
            "    get:\n"
            "      summary: Read\n"
        )
        result = self.check_routes(self.table(), spec=text[:at] + extra + text[at:])
        self.assertEqual(1, result.returncode)
        self.assertIn("in bringyour.yml but NOT registered", result.stderr)
        self.assertIn("GET /network/v4-only", result.stderr)

    def test_check_routes_still_refuses_api_drift(self):
        # the carve-out must not take the rest of the spec out of the check
        result = self.check_routes(self.table(), api_routes=[("GET", "/undocumented")])
        self.assertEqual(1, result.returncode)
        self.assertIn("registered but NOT in bringyour.yml", result.stderr)


if __name__ == "__main__":
    unittest.main()
