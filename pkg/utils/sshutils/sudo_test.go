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
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSudoCommand(t *testing.T) {
	script := `printf '%s' 'a && b' | cat && printf '!' && if true; then printf 'yes'; fi`
	for _, password := range []bool{false, true} {
		cmd := sudoCommand(script, password)
		// Simulate the sudo argument parser. Keep the script as one argument.
		run := exec.CommandContext(t.Context(), "sh")
		run.Stdin = strings.NewReader(`sudo() { while [ "$1" != "--" ]; do shift; done; shift; "$@"; }; ` + cmd)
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
	for _, name := range []string{"SudoPassword", "SudoPasswordFile"} {
		field, ok := reflect.TypeFor[SSH]().FieldByName(name)
		if !ok || field.Tag.Get("json") != "-" || field.Tag.Get("yaml") != "-" {
			t.Fatalf("%s must be excluded from JSON and YAML", name)
		}
	}
	s.SudoPasswordFile = ""
	if got, readErr := s.sudoPassword(); readErr != nil || got != "prompt" {
		t.Fatal("ignored prompted password")
	}

	s.SudoPassword = ""
	if got, readErr := s.sudoPassword(); readErr != nil || got != "login" {
		t.Fatal("missing compatibility fallback")
	}
}

func TestBuildEcho(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test's && file")
	value := "a ' \n && $HOME"
	run := exec.CommandContext(t.Context(), "sh")
	run.Stdin = strings.NewReader(WrapEcho(value, path))
	if err := run.Run(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != value+"\n" {
		t.Fatal("value changed")
	}
}
