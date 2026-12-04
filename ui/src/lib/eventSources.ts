/**
 * Event source presets: how each alerting tool is told where to send alerts, and what it
 * must send to prove who it is. A preset picks the protocol (Standard Webhooks,
 * CloudEvents 1.0, Bearer) and writes the copy-paste steps, with the real address filled in.
 */
import type { TriggerAuthMode, TriggerProtocol } from '../api/integrations'

export type PresetId = 'elastic' | 'alertmanager' | 'splunk' | 'cloudevents' | 'standard_webhooks' | 'generic'

export interface Snippet {
  label: string
  language: string
  code: string
}

export interface EventSourcePreset {
  id: PresetId
  title: string
  blurb: string
  authMode: TriggerAuthMode
  protocol: TriggerProtocol
  /** The one-line description of how this tool proves itself. */
  auth: string
  /** What a person does in the tool. `secret` is shown once, so these steps may not have it later. */
  steps: (url: string) => string[]
  snippets: (url: string, secret: string) => Snippet[]
}

const AUTH_HEADER = (secret: string) => `Authorization: Bearer ${secret}`

export const PRESETS: EventSourcePreset[] = [
  {
    id: 'elastic',
    title: 'Elastic Security',
    blurb: 'Detection rule alerts from Kibana.',
    authMode: 'bearer',
    protocol: 'raw',
    auth: 'Bearer token in an Authorization header',
    steps: (url) => [
      'In Kibana open Stack Management → Rules and Connectors → Connectors, and create a Webhook connector.',
      'Method POST. URL: ' + url,
      'Authentication: None. Add the two headers shown below (Authorization and Content-Type).',
      'Add the connector as an action of your detection rule, with the body shown below, then save.',
    ],
    snippets: (_url, secret) => [
      { label: 'Headers', language: 'text', code: `${AUTH_HEADER(secret)}\nContent-Type: application/json` },
      {
        label: 'Action body',
        language: 'json',
        code: '{\n  "rule": { "name": "{{rule.name}}", "severity": "{{context.rule.severity}}" },\n  "alert_id": "{{alert.id}}",\n  "reason": "{{context.alerts.0.reason}}"\n}',
      },
    ],
  },
  {
    id: 'alertmanager',
    title: 'Prometheus Alertmanager',
    blurb: 'Firing alerts from Prometheus and Grafana.',
    authMode: 'bearer',
    protocol: 'raw',
    auth: 'Bearer token in an Authorization header',
    steps: () => [
      'Add a receiver to alertmanager.yml using the configuration below.',
      'Route the alerts you want triaged to that receiver.',
      'Reload Alertmanager (a SIGHUP or POST /-/reload).',
    ],
    snippets: (url, secret) => [
      {
        label: 'alertmanager.yml',
        language: 'yaml',
        code: `receivers:\n  - name: agent-orca\n    webhook_configs:\n      - url: ${url}\n        send_resolved: false\n        http_config:\n          authorization:\n            type: Bearer\n            credentials: ${secret}`,
      },
    ],
  },
  {
    id: 'splunk',
    title: 'Splunk',
    blurb: 'Saved search and Enterprise Security alerts.',
    authMode: 'bearer',
    protocol: 'raw',
    auth: 'Bearer token in an Authorization header',
    steps: (url) => [
      "Splunk's built-in Webhook alert action cannot add headers. Use a webhook alert action app that lets you set one, or a Splunk SOAR playbook.",
      'Create or edit the alert, and add that webhook action. URL: ' + url,
      'Add the header shown below and send the result as JSON.',
    ],
    snippets: (_url, secret) => [{ label: 'Header', language: 'text', code: AUTH_HEADER(secret) }],
  },
  {
    id: 'cloudevents',
    title: 'CloudEvents',
    blurb: 'Any sender of CloudEvents 1.0 (Knative, Falco, Argo Events, event buses).',
    authMode: 'bearer',
    protocol: 'cloudevents',
    auth: 'Bearer token; structured or binary CloudEvents',
    steps: (url) => [
      'Point your sink or broker at ' + url + ' using the HTTP protocol binding.',
      'Send either structured mode (application/cloudevents+json) or binary mode (ce-* headers).',
      'Each event\u2019s data becomes the alert. Its id makes retries safe: the same id is never run twice.',
    ],
    snippets: (url, secret) => [
      {
        label: 'Structured mode',
        language: 'bash',
        code: `curl -X POST '${url}' \\\n  -H '${AUTH_HEADER(secret)}' \\\n  -H 'Content-Type: application/cloudevents+json' \\\n  -d '{"specversion":"1.0","id":"evt-1","source":"/my/sensor","type":"example.alert","data":{"title":"Impossible travel"}}'`,
      },
      {
        label: 'Binary mode',
        language: 'bash',
        code: `curl -X POST '${url}' \\\n  -H '${AUTH_HEADER(secret)}' \\\n  -H 'ce-specversion: 1.0' -H 'ce-id: evt-2' -H 'ce-source: /my/sensor' -H 'ce-type: example.alert' \\\n  -H 'Content-Type: application/json' \\\n  -d '{"title":"Impossible travel"}'`,
      },
    ],
  },
  {
    id: 'standard_webhooks',
    title: 'Standard Webhooks',
    blurb: 'Senders that sign with the Standard Webhooks spec (Svix and compatible).',
    authMode: 'standard_webhooks',
    protocol: 'raw',
    auth: 'Signed webhook-id, webhook-timestamp and webhook-signature headers',
    steps: (url) => [
      'Give the sender this endpoint: ' + url,
      'Give it the signing secret (it starts with whsec_) exactly as shown below.',
      'Deliveries older than five minutes are refused, and a repeated webhook-id is answered but not run again.',
    ],
    snippets: (url, secret) => [
      {
        label: 'Sign with the official library (Python)',
        language: 'python',
        code: `import requests\nfrom datetime import datetime, timezone\nfrom standardwebhooks import Webhook\n\nbody = '{"title":"Unusual outbound traffic"}'\nnow, msg_id = datetime.now(timezone.utc), "msg_1"\nsig = Webhook("${secret}").sign(msg_id, now, body)\nrequests.post("${url}", data=body, headers={\n    "webhook-id": msg_id, "webhook-timestamp": str(int(now.timestamp())), "webhook-signature": sig,\n    "Content-Type": "application/json"})`,
      },
    ],
  },
  {
    id: 'generic',
    title: 'Other webhook',
    blurb: 'Any tool that can send an HTTP POST with a header.',
    authMode: 'bearer',
    protocol: 'raw',
    auth: 'Bearer token in an Authorization header',
    steps: (url) => [
      'Configure the tool to POST its alert as JSON to ' + url,
      'Add the Authorization header shown below.',
    ],
    snippets: (url, secret) => [
      {
        label: 'curl',
        language: 'bash',
        code: `curl -X POST '${url}' \\\n  -H '${AUTH_HEADER(secret)}' \\\n  -H 'Content-Type: application/json' \\\n  -d '{"title":"Test alert","severity":"low"}'`,
      },
    ],
  },
]

export const presetById = (id: string | undefined): EventSourcePreset =>
  PRESETS.find((p) => p.id === id) ?? PRESETS[PRESETS.length - 1]

export type SourceState = 'On' | 'Setup not finished' | 'Needs attention' | 'Off'

/** The status a source's card shows, the same words Chat apps use. */
export function sourceState(t: { enabled: boolean; fireCount: number; lastFiredAt?: string; lastAuthError?: string; lastAuthErrorAt?: string }): SourceState {
  if (!t.enabled) return 'Off'
  const refusedSince = t.lastAuthError && (!t.lastFiredAt || (t.lastAuthErrorAt ?? '') > t.lastFiredAt)
  if (refusedSince) return 'Needs attention'
  if (t.fireCount === 0) return 'Setup not finished'
  return 'On'
}
