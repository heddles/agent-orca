# Antigravity CLI (`agy`) in a sandbox

Run Google's Antigravity CLI inside an agent-orca [sandbox](openshell-sandbox.md) with `harness: agy`. The operator
reads the CLI's output the way it does for [Claude Code](claude-code-subscription.md): **the run's output is the
CLI's answer, and what the CLI did is in the run's trace.**

> **Read Google's terms first.** Whether and how you may run `agy` from automation, on which plan, from which
> machines, is set by Google's Antigravity terms, not by agent-orca. Read the current
> [Antigravity Additional Terms](https://antigravity.google/terms). A subscription belongs to one person: do not run
> this as a shared service for other users. agent-orca does not read or store the CLI's sign-in.

## What the harness does

With `runtime.harness: agy` the operator:

- takes the run's **output** from the CLI's final result: the `response` of a successful run, or the `error` of a
  failed one (and the run is marked failed if the CLI reports a status other than `SUCCESS`);
- records the CLI's **steps in the trace** when it runs with `--output-format stream-json`: the working directory and
  permission mode (`init`), each tool call and its result, each message, and the final result with its token usage and
  turn count;
- leaves out the sandbox supervisor's own log lines (below).

The CLI must run headless: `agy -p "<task>"`.

| `--output-format` | Output | Trace |
|---|---|---|
| `stream-json` | the answer | init, tool calls and results, messages, result with usage |
| `json` | the answer | the result with usage only |
| `text` (the default) | not understood: the raw log is the output | none |

Use `stream-json` when you want to see what the agent did. Without `harness: agy` an agent's output is the log of
its main process, as for any sandboxed agent.

## Sandbox supervisor lines

The sandbox supervisor writes to the same log as the agent, for example
`... WARN openshell_sandbox::process: runtime cgroup pids.max is unlimited`. A run's output is what automations
read, so **for every sandboxed run, with or without a harness, those lines are removed from the run's output.** They
are the supervisor's warnings, not something the agent printed. Network decisions the supervisor makes are in the
trace as they always were.

## Sign-in

`agy` signs itself in and keeps its session in its own keyring; Google documents no way to pass a personal-plan
credential by variable or file. A sandbox cannot mount a Secret, so the session has to persist on a
[class volume](openshell-sandbox.md#class-volumes), and the one-time sign-in is interactive. The CLI uses the Linux
Secret Service over D-Bus, which a container image has to provide (a private session bus and a keyring daemon started
around the command). Treat the volume like a password: whoever can read it can act as that login.

Do not put the plan's token in a Secret and have the class inject it: that is using the plan's credentials outside the
CLI, which Google's terms address.

## Network

`agy` needs Google hosts that are not published for personal plans. Start the class with no more than the model API
and let [egress approvals](openshell-sandbox.md#egress-approvals) show the rest. Seen from one release (1.5.x, personal
plan): `daily-cloudcode-pa.googleapis.com` (model calls), `www.googleapis.com`, `aicode.googleapis.com` (account info
and settings), `play.googleapis.com` (telemetry) and `lh3.googleusercontent.com` (profile picture). Which of these to
allow is your decision; the CLI ran with the last three blocked.

## Example

```yaml
spec:
  runtime:
    harness: agy
    framework: openai-compatible
    inputMode: env
    sandbox: {provider: openshell, classRef: agy}
    command: ["sh", "-c"]
    args:
      - |
        exec agy-session agy -p "$AGENTORC_INPUT" --output-format stream-json --mode accept-edits
```

To let this agent use [Agent Boards](agent-boards.md#wrapper-scripts), the script has to write the board MCP server
into `agy`'s config, because the operator does not rewrite a wrapper command.

`agy-session` stands for whatever starts the CLI with its keyring in your image. `accept-edits` is one of the CLI's
permission modes; a tool call that needs approval in a headless run is skipped, not forced. Avoid
`--dangerously-skip-permissions`.
