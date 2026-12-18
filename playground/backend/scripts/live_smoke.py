"""One real turn of each scenario, without the web stack.

Runs the same agent the service runs (app/playground/agent.py) against a real agentbox and
a real model on Amazon Bedrock, prints what happens and saves the artifacts.

    AGENTBOX_URL=https://agentbox.example.com \\
    AGENTBOX_TOKEN=<an access token for agentbox> \\
    AWS_REGION=us-west-2 \\
    python scripts/live_smoke.py [code-interpreter-box] [tool-box] [research-desk] ...

    AGENTBOX_URL        base URL of agentbox (MCP at <url>/mcp)
    AGENTBOX_TOKEN      a ready token for agentbox with the scopes box:use browser:use
                        browser:cdp browser:view search:use toolset:use agent:use. It is sent
                        to agentbox only.
    PLAYGROUND_MODEL    Bedrock model or inference-profile id (default: the config default)
    SMOKE_OUT           where artifacts are written (default /tmp/agentbox-playground-smoke)
    SMOKE_PROMPT_<ID>   a message to use instead of the scenario's first starter prompt,
                        e.g. SMOKE_PROMPT_CUSTOM_IMAGE_BOX
    DESKTOP_ENVIRONMENT, CODE_ENVIRONMENT, BROWSER_ENVIRONMENT
                        environment names in that agentbox (default desktop, code, browser)
    TOOLSET, TOOLSET_TARGET, MANAGED_AGENT
                        the toolset, its gateway target and the managed agent in that agentbox
                        (default: the config defaults)

AWS credentials come from the default chain. The exit status is 0 when every scenario
ended without an error event and, where its tools can show a file or a screenshot, showed
at least one artifact. Like the service, the script creates the scenario's box before the
agent runs and closes what the scenario opened when it is over.
"""

from __future__ import annotations

import asyncio
import os
import sys
from pathlib import Path

import httpx

from app.playground.agent import AgentSettings, ClaudeAgent, Turn
from app.playground.agentbox import AgentboxClient
from app.playground.artifacts import ArtifactStore
from app.playground.boxes import CODE_INTERPRETER, CUSTOM_IMAGE, close, ensure_box
from app.playground.conversations import Conversations
from app.playground.scenarios import SCENARIOS, Scenario
from app.playground.tools import OwnTools
from infra.config import AgentConfig, ScenarioConfig

OWNER = "smoke"
# `Scenario.box` -> the environment in that agentbox and the kind of box it is.
BOXES = {
    "code": (os.environ.get("CODE_ENVIRONMENT", "code"), CODE_INTERPRETER),
    "desktop": (os.environ.get("DESKTOP_ENVIRONMENT", "desktop"), CUSTOM_IMAGE),
}


async def run_scenario(scenario: Scenario, agent: ClaudeAgent, http: httpx.AsyncClient, out: Path) -> bool:
    conversations = Conversations(
        max_per_owner=4, ttl_seconds=3600, browser_environment=os.environ.get("BROWSER_ENVIRONMENT", "browser")
    )
    artifacts = ArtifactStore(max_bytes=32 << 20, max_bytes_per_owner=256 << 20, ttl_seconds=3600)
    agentbox = AgentboxClient(http, os.environ["AGENTBOX_URL"], os.environ["AGENTBOX_TOKEN"])
    conversation = conversations.start(OWNER, scenario)
    own = OwnTools(OWNER, conversation.conversation_id, agentbox, artifacts, conversation.browser)
    variable = "SMOKE_PROMPT_" + scenario.scenario_id.upper().replace("-", "_")
    message = os.environ.get(variable) or scenario.starter_prompts[0]
    print(f"\n=== {scenario.scenario_id}: {message}", flush=True)

    failed, saved, in_text = False, 0, False
    box_id = ""
    try:
        if scenario.box:
            environment, kind = BOXES[scenario.box]
            _, box = await ensure_box(agentbox, conversation, environment, kind)
            box_id = box.box_id
            print(f"  ** box {box_id} ({environment})", flush=True)
        if scenario.starts_browser:
            await own.start_browser()
            for event in own.events:
                print(f"  ** watch link: {event.watch_link.url}", flush=True)
            own.events.clear()
        async for event in agent.run(Turn(conversation, message, agentbox, own, box_id)):
            kind = event.WhichOneof("event")
            if kind == "text_delta":
                print(event.text_delta.text, end="", flush=True)
                in_text = True
                continue
            if in_text:
                print(flush=True)
                in_text = False
            if kind == "tool_started":
                print(f"  -> {event.tool_started.summary}", flush=True)
            elif kind == "tool_finished":
                mark = "failed" if event.tool_finished.failed else "ok"
                print(f"  <- {event.tool_finished.tool} {mark}: {event.tool_finished.summary[:160]}", flush=True)
            elif kind == "artifact_added":
                stored = artifacts.get(OWNER, event.artifact_added.artifact_id)
                assert stored is not None
                path = out / f"{scenario.scenario_id}-{saved + 1}-{stored.name}"
                path.write_bytes(stored.data)
                saved += 1
                print(f"  ** artifact {stored.media_type} {len(stored.data)} bytes -> {path}", flush=True)
            elif kind == "watch_link":
                print(f"  ** watch link: {event.watch_link.url}", flush=True)
            elif kind == "box_opened":
                print(f"  ** opened {event.box_opened.name} {event.box_opened.box_id}", flush=True)
            elif kind == "error":
                failed = True
                print(f"  !! {event.error.reason}: {event.error.message}", flush=True)
    finally:
        closed, left = await close(agentbox, conversation)
        print(f"  ** closed {len(closed)}, could not close {len(left)}", flush=True)
    if in_text:
        print(flush=True)
    print(f"=== {scenario.scenario_id}: {'FAILED' if failed else 'ok'}, {saved} artifact(s)", flush=True)
    shows = bool({"show_file", "browser_screenshot"} & set(scenario.own_tools))
    return not failed and (saved > 0 or not shows)


async def main(names: list[str]) -> int:
    for variable in ("AGENTBOX_URL", "AGENTBOX_TOKEN"):
        if not os.environ.get(variable):
            print(f"{variable} is not set", file=sys.stderr)
            return 2
    unknown = [name for name in names if name not in SCENARIOS]
    if unknown:
        print(f"unknown scenario: {', '.join(unknown)} (known: {', '.join(SCENARIOS)})", file=sys.stderr)
        return 2
    out = Path(os.environ.get("SMOKE_OUT", "/tmp/agentbox-playground-smoke"))
    out.mkdir(parents=True, exist_ok=True)
    defaults, names_in_agentbox = AgentConfig(), ScenarioConfig()
    agent = ClaudeAgent(
        AgentSettings(
            model=os.environ.get("PLAYGROUND_MODEL", defaults.model),
            aws_region=os.environ.get("AWS_REGION", ""),
            max_turns=defaults.maxTurns,
            turn_timeout_seconds=defaults.turn_timeout_seconds,
            state_dir="",
            toolset=os.environ.get("TOOLSET", names_in_agentbox.toolset),
            toolset_target=os.environ.get("TOOLSET_TARGET", names_in_agentbox.toolsetTarget),
            managed_agent=os.environ.get("MANAGED_AGENT", names_in_agentbox.managedAgent),
        )
    )
    results: dict[str, bool] = {}
    async with httpx.AsyncClient(timeout=60.0) as http:
        for name in names or list(SCENARIOS):
            results[name] = await run_scenario(SCENARIOS[name], agent, http, out)
    print("\n" + "  ".join(f"{name}={'ok' if ok else 'FAILED'}" for name, ok in results.items()))
    return 0 if all(results.values()) else 1


if __name__ == "__main__":
    sys.exit(asyncio.run(main(sys.argv[1:])))
