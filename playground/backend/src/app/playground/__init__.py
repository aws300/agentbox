"""The playground: a Claude Agent SDK agent that works through agentbox for a signed-in user.

Read in this order:

    delegation.py     how the playground gets a token to act for the user (the reference flow)
    agentbox.py       the few agentbox HTTP calls the playground makes itself
    scenarios.py      the two scenarios: a system prompt and a tool set each
    tools.py          the agent's own tools (show_file, browser_*, watch_link)
    agent.py          the Claude Agent SDK run: options, tool restriction, events
    boxes.py          what a conversation opened in agentbox, and closing it
    conversations.py  per-user conversations, in memory
    artifacts.py      files the agent showed, in memory

`app/services/playground_service.py` is the API in front of them.
"""
