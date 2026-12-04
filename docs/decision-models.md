# Decision Models

Decision models (such as **System One-style** endpoints like TypeSafe's *jev* or OpenRouter's Decisions API) answer typed questions about an input and return calibrated probabilities instead of prose. They are fast, inexpensive, and produce numeric values that controllers can threshold deterministically—making them ideal for safety gating, triage, moderation, and routing where code, not an LLM, should decide what happens next.

## Overview

Agent Orca supports decision models across four layers:

1. **Decision Contract (`internal/dispatch/decision`)**: Typed questions (`noul`, `choice`, `score`) and `refusal` answers over a structured `State` (plain text, JSON object, or typed content parts `{type: text | image | audio}`).
2. **`ModelProvider` (`spec.protocol: decisions`)**: Registers a decision model endpoint with `baseURL`, `model`, `credentialsRef`, `capabilities`, pricing `constraints`, and active endpoint readiness probing.
3. **`ProviderDecider` & Wire Adapters (`internal/dispatch/providerdecider`)**: Runs in the operator (never in a shared service), enforces tenancy and Secret namespace isolation, checks declared modalities, and translates the contract onto vendor wire formats (`systemone` first). Optionally usable by `TenantConfig.spec.dispatch`.
4. **`AgentWorkflow` (`type: decision`)**: Runs a decision model directly as a deterministic workflow step with no LLM call and no `AgentRun`, writing the matched route label to `steps["<name>"].output` and recording raw score, probabilities, tokens, and cost in step status.

---

## Registering a Decision ModelProvider

Set `spec.protocol: decisions` on a `ModelProvider`. Existing `chat` providers remain unchanged (`protocol` defaults to `chat`).

```yaml
apiVersion: agentorca.agentorca.io/v1alpha1
kind: ModelProvider
metadata:
  name: my-decision-model
  namespace: team-a
spec:
  protocol: decisions
  wireFormat: systemone              # default when protocol is decisions
  model: jev-latest                  # sent as "model" on the wire
  baseURL: https://api.typesafe.ai/v1/systemone
  credentialsRef:
    name: systemone-credentials
    key: api-key
  capabilities:
    - decision
    - text                           # image and audio reserved for future releases
  constraints:
    costPerMillionInputTokens: "0.042"
    costPerMillionOutputTokens: "0"
```

### Readiness Probing

For `protocol: decisions`, `ModelProviderReconciler` validates the spec, enforces tenant reference rules, reads `credentialsRef` from the provider's own namespace, and probes the endpoint:

- By default, it sends a minimal `noul` probe request through the registered wire adapter (`systemone`) to verify endpoint reachability, credentials, and response parsing.
- For self-hosted endpoints exposing a dedicated health check route, set `spec.healthPath: /healthz` to probe with an authenticated `GET` instead.
- `chat` providers retain their existing spec-only validation and never make outbound calls from the operator.

Providers with `protocol: decisions` cannot be referenced by chat `ModelSelector`s or evaluation judges.

---

## Using Decision Steps in AgentWorkflow

A `type: decision` step evaluates a decision model directly from the operator and maps its answer to a deterministic output label using `decision.route`. Downstream steps branch using the existing equality `condition` (`steps["gate"].output == "review"`).

### Example: Safety Gate (`noul`)

```yaml
apiVersion: agentorca.agentorca.io/v1alpha1
kind: AgentWorkflow
metadata:
  name: moderated-request
  namespace: team-a
spec:
  steps:
    - name: gate
      type: decision
      decision:
        providerRef: my-decision-model
        question:
          type: noul
          instructions: "Is this input unsafe?"
        input: "{{params.payload}}"
        route:
          - max: "0.03"
            output: allow
          - min: "0.95"
            output: block
          - output: review

    - name: handle-safe
      type: agent
      agentRef: responder
      input: "Handle request: {{params.payload}}"
      dependsOn: [gate]
      condition: 'steps["gate"].output == "allow"'

    - name: human-review
      type: approval
      approval:
        message: "Review flagged request: {{params.payload}}"
      dependsOn: [gate]
      condition: 'steps["gate"].output == "review"'
```

### Question Types & Routing Rules

| Question Type | Spec Fields | Answer | Routing (`decision.route`) |
|---|---|---|---|
| `noul` | `instructions` | `P(yes) ∈ [0, 1]` | First matching `min`/`max` bound (inclusive); catch-all `{output: ...}` recommended |
| `choice` | `criteria: {key: desc}`, optional `instructions` | Winning option key + per-option probabilities + confidence | Optional; defaults to winning option key. Rules may match `choice` and `minProbability` |
| `score` | `scale: [level0, level1, ...]`, optional `instructions` | Expected score `∈ [0, N-1]` + per-level probabilities + confidence | First matching `min`/`max` bound (inclusive) |

### Observability, Spend & Failure Handling

- Every decision step records `status.steps[*].decision` containing `provider`, `model`, `questionType`, `score` (for `noul`/`score`), `choice`, `confidence`, `probabilities`, `inputTokens`, `outputTokens`, and `costUSD`.
- Step cost is mirrored to `status.steps[*].spendUSD`, included in `status.totalSpendUSD`, and enforced against `spec.budgetCap`.
- A refusal, invalid answer, HTTP error, or unmatched route fails the step; `spec.onStepFailure` (`stop` or `continue`) applies identically to other step types.
- Decision steps work inside `AgentWorkflow` loops (including as loop gates) and support step retries.

---

## Using a Decision Model for Agent Dispatch (Optional)

A tenant can point `TenantConfig.spec.dispatch` directly at a decision-protocol `ModelProvider`, or escalate uncertain `local` (`orca-decide`) decisions to it:

```yaml
spec:
  dispatch:
    decider: provider
    providerRef:
      name: my-decision-model
    defaultAgent: helpdesk
```

Or keep `local` as the fast in-cluster front end and escalate only uncertain requests:

```yaml
spec:
  dispatch:
    decider: local
    escalate: true
    providerRef:
      name: my-decision-model
    defaultAgent: helpdesk
```

---

## Future Extensibility: Image & Audio Models

The v1 implementation focuses on text-based System One decision models while preserving clean, non-breaking seams for image and audio models:

1. **Multimodal inputs to decision models**:
   - `decision.State` already supports typed `Part` slices (`text`, `image`, `audio`), and `DecisionStep.Parts` reserves the corresponding CRD field.
   - `ProviderDecider` checks every input part's modality against both `ModelProvider.spec.capabilities` and the wire adapter's `SupportedModalities()`, rejecting undeclared or unimplemented modalities with `ErrUnsupportedModality`.
   - Adding image or audio inputs later requires only implementing the media encoding in a wire adapter and media reference resolution in `DecisionInputPart`—no breaking contract or CRD changes.
2. **Standalone image and audio `ModelProvider`s**:
   - `ModelProviderSpec` separates `protocol`, `model`, `baseURL`, and `wireFormat` from LiteLLM chat fields, and `ModelProviderReconciler` dispatches validation and readiness probing by `protocol`.
   - Future `image` and `audio` protocols (e.g. image generation, vision, STT, TTS) can extend `ModelProviderSpec.Protocol` and add typed `WorkflowStep` sub-blocks without affecting `chat` or `decisions`.
