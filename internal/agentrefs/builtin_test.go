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

package agentrefs

import "testing"

func TestBuiltinToolsIncludesAgentBoards(t *testing.T) {
	want := []string{
		"_board_create", "_board_list", "_board_read",
		"_board_post", "_board_invite", "_board_close",
		"_artifact_put", "_artifact_get", "_artifact_list",
	}
	for _, name := range want {
		if !BuiltinTools[name] {
			t.Errorf("BuiltinTools missing %q", name)
		}
	}
}
