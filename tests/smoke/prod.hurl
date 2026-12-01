# Production smoke tests executed after `helm upgrade --atomic --wait`.
# Run locally or in CI with:
#   hurl --test --variable host=https://euroclear-instant.jasato.com tests/smoke/prod.hurl

# 1. Console liveness & HTTP security headers.
GET {{host}}/api/livez
HTTP 200
[Asserts]
jsonpath "$.status" == "ok"
header "Content-Security-Policy" contains "default-src 'self'"
header "X-Frame-Options" == "DENY"
header "X-Content-Type-Options" == "nosniff"
header "Strict-Transport-Security" contains "max-age=63072000"

# 2. EPC Verification of Payee (Console BFF -> payments-api -> Rust vop-service).
POST {{host}}/api/vop
Content-Type: application/json
{
  "iban": "ES7921000813610123456789",
  "party_name": "Maria Garcia Lopez",
  "party_type": "natural_person",
  "bic": "CAIXESBBXXX"
}
HTTP 200
[Asserts]
jsonpath "$.outcome" == "MTCH"
jsonpath "$.requires_acknowledgement" == false

# 3. Double-entry ledger invariants (Console BFF -> payments-api -> CNPG Postgres).
GET {{host}}/api/audit/ledger?limit=5
HTTP 200
[Asserts]
jsonpath "$.invariants.ok" == true
jsonpath "$.invariants.unbalanced_journals" == 0
jsonpath "$.invariants.negative_accounts" == 0

# 4. 24/7 Reconciliation liquidity & accounting invariants.
GET {{host}}/api/reconciliation/report
HTTP 200
[Asserts]
jsonpath "$.liquidity.invariants_ok" == true
