// Copyright 2026 The obeam Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pack

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestRefusals packs a module that calls what the VM does not have, and
// holds each refusal to the source line of the call, with the line table in
// the image or left out.
func TestRefusals(t *testing.T) {
	want := []string{
		"refuse.erl:11: refuse:main/0, call_ext at code offset 26: calls ets:new/2, which is no BIF and no function of the modules packed",
		"refuse.erl:13: refuse:main/0, call_ext at code offset 48: calls ets:lookup/2, which is no BIF and no function of the modules packed",
		"refuse.erl:16: refuse:put_one/1, call_ext_only at code offset 82: calls ets:insert/2, which is no BIF and no function of the modules packed",
	}
	for _, lines := range []bool{true, false} {
		_, err := Pack([]string{filepath.Join("testdata", "refuse.beam")}, Options{Lines: lines})
		if err == nil {
			t.Fatalf("lines %v: packed", lines)
		}
		if got, want := err.Error(), strings.Join(want, "\n"); got != want {
			t.Errorf("lines %v:\n%s\nwant\n%s", lines, got, want)
		}
	}
}
