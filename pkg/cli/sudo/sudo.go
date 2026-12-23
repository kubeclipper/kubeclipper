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

package sudo

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"golang.org/x/term"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/logger"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	"github.com/kubeclipper/kubeclipper/pkg/utils/autodetection"
	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

// PreCheckError checks the same privileged shell used for installation.
func PreCheckError(_ string, s *sshutils.SSH, streams options.IOStreams, hosts []string) error {
	access := make(map[string]*sshutils.SSH, len(hosts))
	for _, host := range hosts {
		access[host] = s.ForHost(host)
	}
	return CheckHosts(hosts, access, streams, sshutils.SSHCmdWithSudo)
}

// CheckHosts checks every host before installation. Only the read-only probe
// is retried; prompts are serialized after the parallel probes finish.
func CheckHosts(hosts []string, access map[string]*sshutils.SSH, streams options.IOStreams, run sshutils.SSHRunCmd) error {
	var ask func(string) (string, error)
	if in, ok := streams.In.(*os.File); ok && term.IsTerminal(int(in.Fd())) {
		ask = func(prompt string) (string, error) {
			out := streams.ErrOut
			if out == nil {
				out = os.Stderr
			}
			fmt.Fprint(out, prompt)
			data, err := term.ReadPassword(int(in.Fd()))
			fmt.Fprintln(out)
			return string(data), err
		}
	}
	return checkHosts(hosts, access, run, ask)
}

func checkHosts(hosts []string, access map[string]*sshutils.SSH, run sshutils.SSHRunCmd, ask func(string) (string, error)) error {
	// A rejected replacement must not overwrite either the live or persisted credentials.
	candidates := make([]sshutils.SSH, len(hosts))
	failures := sshutils.HostErrorsIndexed(hosts, func(i int, host string) error {
		if access[host] == nil {
			return fmt.Errorf("missing connection settings")
		}
		candidates[i] = *access[host]
		candidates[i].RecordHostKey = true
		return probeHost(&candidates[i], host, run)
	})
	var updates []string
	for i, failure := range failures {
		host := hosts[i]
		s := &candidates[i]
		prompted, err := retryCredentials(s, host, run, ask, failure)
		if errors.Is(err, errPromptCanceled) {
			return err
		}
		if err != nil {
			failures[i] = fmt.Errorf("node %s, check sudo: %w", host, err)
			continue
		}
		failures[i] = nil
		s.RecordHostKey = false
		*access[host] = *s
		if prompted || s.RememberCredentials {
			updates = append(updates, host)
		}
	}
	if len(updates) > 0 {
		if err := options.SaveSSH(updates, access); err != nil {
			failures = append(failures, fmt.Errorf("save verified SSH credentials: %w", err))
		}
	}
	return errors.Join(failures...)
}

func probeHost(s *sshutils.SSH, host string, run sshutils.SSHRunCmd) error {
	if err := s.ValidateTarget(host); err != nil {
		return err
	}
	result, err := run(s, host, "id -u")
	if err = sshutils.DefaultWalk(result, err); err != nil {
		if s.User != "root" && result.ExitCode > 0 && sudoRejected(result.Stderr) {
			return fmt.Errorf("%w: %w", errSudoPassword, err)
		}
		return err
	}
	if strings.TrimSpace(result.Stdout) != "0" {
		return fmt.Errorf("expected effective UID 0, got %q", strings.TrimSpace(result.Stdout))
	}
	return nil
}

func retryCredentials(s *sshutils.SSH, host string, run sshutils.SSHRunCmd,
	ask func(string) (string, error), err error) (bool, error) {
	tries := map[string]int{}
	for err != nil {
		var label, flag string
		switch {
		case errors.Is(err, sshutils.ErrLoginPassword):
			label, flag = "SSH password", "--ssh-password"
		case errors.Is(err, sshutils.ErrKeyPassword):
			label, flag = "Private key passphrase", "--ssh-key-passphrase"
		case errors.Is(err, errSudoPassword):
			label, flag = "Sudo password", "--sudo-password-file"
		}
		if flag == "" {
			break
		}
		if ask == nil || tries[flag] >= 2 {
			err = fmt.Errorf("%w (provide %s to replace the credential)", err, flag)
			break
		}
		tries[flag]++
		value, readErr := ask(fmt.Sprintf("%s for %s@%s (required or rejected, %d/2): ", label, s.User, host, tries[flag]))
		if readErr != nil {
			return false, fmt.Errorf("%w: read %s: %w", errPromptCanceled, label, readErr)
		}
		if value == "" {
			return false, fmt.Errorf("%s %w for %s", label, errPromptCanceled, host)
		}
		switch flag {
		case "--ssh-password":
			s.Password, s.PasswordFile = value, ""
		case "--ssh-key-passphrase":
			s.PkPassword = value
		case "--sudo-password-file":
			s.SudoPassword, s.SudoPasswordFile = value, ""
		}
		err = probeHost(s, host, run)
	}
	return len(tries) > 0, err
}

var errPromptCanceled = errors.New("entry canceled")
var errSudoPassword = errors.New("sudo password required or rejected")

func sudoRejected(stderr string) bool {
	for _, msg := range []string{"a password is required", "incorrect password attempt", "Sorry, try again."} {
		if strings.Contains(stderr, msg) {
			return true
		}
	}
	return false
}

// MultiNIC check node has multi NIC but node specify ip-detect flag.
func MultiNIC(name string, sshConfig *sshutils.SSH, streams options.IOStreams, allNodes []string, ipDetect string) bool {
	return MultiNICError(name, sshConfig, streams, allNodes, ipDetect) == nil
}

// MultiNICError verifies IP detection safety and preserves the reason when the user declines to continue.
func MultiNICError(name string, sshConfig *sshutils.SSH, streams options.IOStreams, allNodes []string, ipDetect string) error {
	logger.Infof("============>%s PRECHECK ...", name)
	if ipDetect != "" && ipDetect != autodetection.MethodFirst {
		logger.Infof("============>%s PRECHECK OK!", name)
		return nil
	}
	var multiNICNodes []string
	multi := make([]bool, len(allNodes))
	errs := sshutils.HostErrorsIndexed(allNodes, func(i int, host string) error {
		result, err := sshutils.SSHCmd(sshConfig, host, "ip -o link show")
		if err != nil {
			return fmt.Errorf("detect network interfaces on %s: %w", host, err)
		}
		var names []string
		for line := range strings.SplitSeq(result.Stdout, "\n") {
			if fields := strings.SplitN(line, ": ", 3); len(fields) >= 2 {
				iface, _, _ := strings.Cut(fields[1], "@")
				names = append(names, iface)
			}
		}
		multi[i] = len(filterLogicIface(names)) > 1
		return nil
	})
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for i, host := range allNodes {
		if multi[i] {
			multiNICNodes = append(multiNICNodes, host)
		}
	}
	if len(multiNICNodes) == 0 {
		logger.Infof("============>%s PRECHECK OK!", name)
		return nil
	}
	return handleMultiNICWarning(name, streams, multiNICNodes)
}

func handleMultiNICWarning(name string, streams options.IOStreams, multiNICNodes []string) error {
	logger.Warnf("node has multiple network interfaces, --ip-detect not specified (default: first-found may choose wrong interface):")
	for _, host := range multiNICNodes {
		logger.Warnf("  - [agent@%s]", host)
	}
	if options.AssumeYes {
		logger.Infof("skip this error,continue exec cmd")
		return nil
	}
	logger.Errorf("===========>%s PRECHECK FAILED!", name)
	fmt.Fprintln(streams.Out, "node has multi nic,and --ip-detect flag not specified,default ip "+
		"detect method is 'first-found',which maybe chose a wrong one,you can add --ip-detect flag to specify it.")
	fmt.Fprint(streams.Out, "Ignore this error, still exec cmd? Please input (yes/no)")
	if utils.AskForConfirmation() {
		return nil
	}
	return fmt.Errorf(
		"%s precheck failed: nodes have multiple network interfaces and "+
			"--ip-detect is first-found: %s", name, strings.Join(multiNICNodes, ", "),
	)
}

func filterLogicIface(ifcaes []string) []string {
	if len(autodetection.DefaultInterfacesToExclude) == 0 {
		return ifcaes
	}
	excludeRegexp, _ := regexp.Compile("(" + strings.Join(autodetection.DefaultInterfacesToExclude, ")|(") + ")")
	ret := make([]string, 0, len(ifcaes))
	for _, ifcae := range ifcaes {
		if !excludeRegexp.MatchString(ifcae) {
			ret = append(ret, ifcae)
		}
	}
	return ret
}
