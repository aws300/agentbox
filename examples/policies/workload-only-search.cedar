// Web search only for unattended workloads (a CI job, a scheduled agent), never for people or
// for agents acting for a person.
//
// default.cedar permits search to everyone ("default-search"). A forbid wins over every permit,
// so this file narrows it without editing default.cedar. principal.kind is always present:
// "user", "delegated" or "workload".
@id("example-search-workloads-only")
forbid (principal, action == Action::"search:query", resource)
unless { principal.kind == "workload" };
