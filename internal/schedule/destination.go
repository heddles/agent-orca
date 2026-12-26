/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package schedule

import agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"

// WithChatDestination is n with its destination replaced by a chat target
// (channel or direct message). What is sent (on, includeOutput) stays n's.
func WithChatDestination(n *agentorcav1alpha1.ScheduleNotify, to agentorcav1alpha1.ScheduleChatTarget) *agentorcav1alpha1.ScheduleNotify {
	out := n.DeepCopy()
	if to.Kind == "" {
		to.Kind = "slack"
	}
	out.Channel, out.Slack, out.Chat = "", nil, &to
	return out
}

// WithSlackDestination is n with its destination replaced by a Slack channel.
// What is sent (on, includeOutput) stays n's.
func WithSlackDestination(n *agentorcav1alpha1.ScheduleNotify, to agentorcav1alpha1.ScheduleSlackTarget) *agentorcav1alpha1.ScheduleNotify {
	out := n.DeepCopy()
	out.Channel, out.Chat, out.Slack = "", nil, &to
	return out
}
