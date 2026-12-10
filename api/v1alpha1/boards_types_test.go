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

package v1alpha1

import (
	"reflect"
	"strings"
	"testing"
)

// TestTenantBoardsSpecHasNoDisableSwitch guards the locked-in governance
// invariant: board audit and human steering can never be turned off, so no
// toggle may appear on TenantBoardsSpec or AgentBoardsSpec.
func TestTenantBoardsSpecHasNoDisableSwitch(t *testing.T) {
	for _, typ := range []reflect.Type{reflect.TypeFor[TenantBoardsSpec](), reflect.TypeFor[AgentBoardsSpec]()} {
		for f := range typ.Fields() {
			name := strings.ToLower(f.Name + " " + f.Tag.Get("json"))
			for _, banned := range []string{"enabled", "audit", "humanpost", "allowhuman", "disable"} {
				if strings.Contains(name, banned) {
					t.Errorf("%s.%s looks like a disable switch (%q); human audit and steering are mandatory", typ.Name(), f.Name, banned)
				}
			}
		}
	}
}
