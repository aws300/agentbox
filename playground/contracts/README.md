# Contracts

The platform behaviour of the backend (sign-in, cookie sessions, token validation, REST
routing, rate limits, deadlines, shutdown). The contracts were written so that backends in
several languages (Go, Python, Rust) behave alike, which is why some of them compare the three;
the playground has one backend, in Python, and keeps what that backend's tests run and what
its source refers to.

| File | Used by |
|---|---|
| `auth-rpc-cases.json`, `cookie-session-cases.json` | `backend/tests/test_auth_rpc_contract.py`, `test_cookies.py`, `test_auth_service_cookies.py` |
| `oidc-jwt-validation-cases.json`, `oidc-access-rule-cases.json` | `backend/tests/test_oidc_contract.py`, `test_access_contract.py` |
| `rate-limit-cases.json`, `timeout-cases.json` | `backend/tests/test_rate_limit_contract.py`: the configuration cases only |
| `ratelimit/gcra.lua`, `ratelimit/gcra_cases.json` | the rate-limit bucket; `backend/src/infra/ratelimit/gcra.lua` is a byte-for-byte copy |
| `rate-limiting.md`, `rest.md`, `reflection.md`, `shutdown.md` | specifications the backend's source comments cite |

Not kept: the example service the contracts were first written around (`note.v1`) and everything that used it as its
subject: its storage contract, the REST and reflection case files, and the wire scenarios
inside `rate-limit-cases.json` and `timeout-cases.json` (they name RPCs the playground does
not have and are not run). One difference from the original contracts is deliberate: the session
cookie holds the **access token**, not the ID token (`backend/src/app/server/cookies.py`),
because the playground exchanges it for a token to act for the user.
