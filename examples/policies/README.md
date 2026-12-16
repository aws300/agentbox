# Policy examples

Cedar policies in the style of `backend/configs/policies/default.cedar` (architecture §5.6). The
vocabulary (actions, entity types, `principal.kind`, tags) is described at the top of that file;
more patterns are in `backend/configs/policies/examples.cedar.example`.

| File | What it does |
| --- | --- |
| `department-gated-environment.cedar` | Only department `d_17` may use the `media` environment |
| `workload-only-search.cedar` | Web search for unattended workloads only (a forbid, so it narrows the default permit) |
| `forbid-direct-cdp.cedar` | Nobody gets the direct AWS CDP address (the default already has this rule) |

To use one, add its path under `policy.files` in `agentbox.yaml`. A policy never grants more than
the token's `scope` allows, the default is deny, and a forbid wins over every permit. A policy
that names an unknown action or entity type, or reuses an `@id`, stops agentbox from starting.
