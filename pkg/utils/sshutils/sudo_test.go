/*
 *
 *  * Copyright 2021 KubeClipper Authors.
 *  *
 *  * Licensed under the Apache License, Version 2.0 (the "License");
 *  * you may not use this file except in compliance with the License.
 *  * You may obtain a copy of the License at
 *  *
 *  *     http://www.apache.org/licenses/LICENSE-2.0
 *  *
 *  * Unless required by applicable law or agreed to in writing, software
 *  * distributed under the License is distributed on an "AS IS" BASIS,
 *  * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *  * See the License for the specific language governing permissions and
 *  * limitations under the License.
 *
 */

package sshutils

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSudoCommand(t *testing.T) {
	script := `printf '%s' 'a && b' | cat && printf '!' && if true; then printf 'yes'; fi`
	for _, password := range []bool{false, true} {
		cmd := sudoCommand(script, password)
		// Simulate the sudo argument parser. Keep the script as one argument.
		run := exec.Command("sh", "-c", `sudo() { while [ "$1" != "--" ]; do shift; done; shift; "$@"; }; `+cmd)
		if out, err := run.CombinedOutput(); err != nil || string(out) != "a && b!yes" {
			t.Fatalf("got %q, %v", out, err)
		}
	}
}

func TestSudoPasswordIsRuntimeOnly(t *testing.T) {
	s := &SSH{Password: "login", SudoPassword: "prompt", SudoPasswordFile: filepath.Join(t.TempDir(), "sudo-file")}
	if err := os.WriteFile(s.SudoPasswordFile, []byte("a'b && secret\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := s.sudoPassword(); err != nil || got != "a'b && secret" {
		t.Fatal("incorrect sudo file handling")
	}
	b, err := json.Marshal(s)
	if err != nil || strings.Contains(string(b), "prompt") || strings.Contains(string(b), "sudo-file") {
		t.Fatal("runtime settings persisted")
	}
	s.SudoPasswordFile = ""
	if got, _ := s.sudoPassword(); got != "prompt" {
		t.Fatal("ignored prompted password")
	}
	s.SudoPassword = ""
	if got, _ := s.sudoPassword(); got != "login" {
		t.Fatal("missing compatibility fallback")
	}
}

func TestBuildEcho(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test's && file")
	value := "a ' \n && $HOME"
	if err := exec.Command("sh", "-c", WrapEcho(value, path)).Run(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != value+"\n" {
		t.Fatal("value changed")
	}
}
