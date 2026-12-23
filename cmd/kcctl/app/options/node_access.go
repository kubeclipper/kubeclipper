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

package options

import (
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/spf13/pflag"
	"gopkg.in/yaml.v2"

	"github.com/kubeclipper/kubeclipper/pkg/utils/sshutils"
)

const (
	rootUser        = "root"
	localConnection = "local"
	sshConnection   = "ssh"
	defaultSSHPort  = 22
)

// SSHFlags applies only to this invocation. Defaults must not shadow saved settings.
type SSHFlags struct {
	values *sshutils.SSH
	flags  *pflag.FlagSet
}

func (o *SSHFlags) AddFlags(flags *pflag.FlagSet) {
	o.flags = flags
	o.values = sshutils.NewSSH()
	AddFlagsToSSH(o.values, flags)
}

func SSHFlagsFrom(values *sshutils.SSH, flags *pflag.FlagSet) SSHFlags {
	return SSHFlags{values: values, flags: flags}
}

func (o SSHFlags) Resolve(base *sshutils.SSH) *sshutils.SSH {
	s := sshutils.NewSSH()
	if base != nil {
		*s = *base
	}
	if s.User == "" {
		s.User = rootUser
	}
	if s.Port == 0 {
		s.Port = defaultSSHPort
	}
	if o.flags == nil {
		return s
	}
	if o.flags.Changed("sudo-password-file") {
		s.SudoPasswordFile = o.values.SudoPasswordFile
	}
	if o.flags.Changed(sshUserFlag) {
		s.User = o.values.User
	}
	if o.flags.Changed("ssh-port") {
		s.Port = o.values.Port
	}
	if o.flags.Changed(sshKeyFileFlag) || o.flags.Changed(sshPasswordFlag) {
		s.PasswordFile = ""
		s.Password, s.PkFile, s.PrivateKey, s.PkPassword = o.values.Password, o.values.PkFile, "", ""
	}
	if o.flags.Changed(sshKeyUnlockFlag) {
		s.PkPassword = o.values.PkPassword
	}
	return s
}

// Base64 is reversible. Access to this file grants access to the saved credentials.
type sshEntry struct {
	Password         string `yaml:"password,omitempty"`
	KeyPassword      string `yaml:"privateKeyPassword,omitempty"`
	SudoPassword     string `yaml:"sudoPassword,omitempty"`
	HostKey          string `yaml:"hostKey,omitempty"`
	Connection       string `yaml:"connection,omitempty"`
	User             string `yaml:"user,omitempty"`
	Port             int    `yaml:"port,omitempty"`
	PrivateKey       string `yaml:"privateKey,omitempty"`
	PasswordFile     string `yaml:"passwordFile,omitempty"`
	SudoPasswordFile string `yaml:"sudoPasswordFile,omitempty"`
}
type sshFile struct {
	Defaults sshEntry            `yaml:"defaults,omitempty"`
	Hosts    map[string]sshEntry `yaml:"hosts"`
}

func sshPath() string { return DefaultSSHPath }

func readSSHFile() (sshFile, error) {
	var cfg sshFile
	f, err := os.Open(sshPath())
	if os.IsNotExist(err) {
		return sshFile{Hosts: make(map[string]sshEntry)}, nil
	}
	if err != nil {
		return cfg, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return cfg, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return cfg, fmt.Errorf("%s must be a private regular file (chmod 0600)", sshPath())
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return cfg, err
	}
	// YAML errors may include portions of a secret.
	if err = yaml.UnmarshalStrict(data, &cfg); err != nil {
		return cfg, fmt.Errorf("invalid %s: check YAML syntax and field names", sshPath())
	}
	if cfg.Hosts == nil {
		cfg.Hosts = make(map[string]sshEntry)
	}
	if cfg.Defaults.Password != "" || cfg.Defaults.KeyPassword != "" || cfg.Defaults.SudoPassword != "" || cfg.Defaults.HostKey != "" {
		return cfg, fmt.Errorf("saved credentials must be scoped to a host")
	}
	if cfg.Defaults.Connection != "" {
		return cfg, fmt.Errorf("%s: connection must be set per host", sshPath())
	}
	return cfg, nil
}

func (cfg *sshFile) effective(host string) sshEntry {
	e := cfg.Hosts[host]
	if e.Connection == localConnection {
		return e
	}
	if e.User == "" {
		e.User = cfg.Defaults.User
	}
	if e.Port == 0 {
		e.Port = cfg.Defaults.Port
	}
	if e.PrivateKey == "" && e.PasswordFile == "" && e.Password == "" && e.Connection != sshConnection {
		e.PrivateKey, e.PasswordFile = cfg.Defaults.PrivateKey, cfg.Defaults.PasswordFile
	}
	if e.SudoPasswordFile == "" && e.SudoPassword == "" {
		e.SudoPasswordFile = cfg.Defaults.SudoPasswordFile
	}
	if e.User == "" {
		e.User = rootUser
	}
	if e.Port == 0 {
		e.Port = defaultSSHPort
	}
	return e
}

func decodeCredential(host, field, value string) (string, error) {
	data, err := base64.StdEncoding.Strict().DecodeString(value)
	if err != nil {
		return "", fmt.Errorf("invalid %s for %s in %s", field, host, sshPath())
	}
	return string(data), nil
}

// Targets resolves a command's destinations once, before starting parallel work.
func (o SSHFlags) Targets(hosts []string, input *sshutils.SSH, aio bool) (map[string]*sshutils.SSH, error) {
	cfg, err := readSSHFile()
	if err != nil {
		return nil, err
	}
	result := make(map[string]*sshutils.SSH, len(hosts))
	for _, host := range hosts {
		e, configured := cfg.Hosts[host]
		if aio || e.Connection == localConnection {
			if !sshutils.IsLocalNode(host) {
				return nil, fmt.Errorf("%s: %s is not a local address", sshPath(), host)
			}
			result[host] = sshutils.NewSSH()
			continue
		}
		if e.Connection != "" && e.Connection != sshConnection {
			return nil, fmt.Errorf("%s: invalid connection for %s", sshPath(), host)
		}
		e = cfg.effective(host)
		s := o.remoteTarget(&e, input, configured)
		if restoreErr := o.restoreCredentials(host, s, &e); restoreErr != nil {
			return nil, restoreErr
		}
		if readErr := o.readPasswordFiles(host, s); readErr != nil {
			return nil, readErr
		}
		result[host] = s
	}
	return result, nil
}

// ValidatedTargets checks credentials and addresses locally before a command starts host operations.
func (o SSHFlags) ValidatedTargets(hosts []string, input *sshutils.SSH, aio bool) (map[string]*sshutils.SSH, error) {
	targets, err := o.Targets(hosts, input, aio)
	if err != nil {
		return nil, err
	}
	for _, host := range hosts {
		if err := targets[host].ValidateTarget(host); err != nil {
			return nil, err
		}
	}
	return targets, nil
}

func (o SSHFlags) changed(name string) bool {
	return o.flags != nil && o.flags.Changed(name)
}

func (o SSHFlags) remoteTarget(e *sshEntry, input *sshutils.SSH, configured bool) *sshutils.SSH {
	s := &sshutils.SSH{User: e.User, Port: e.Port, PkFile: e.PrivateKey, PasswordFile: e.PasswordFile, SudoPasswordFile: e.SudoPasswordFile}
	// An explicit deploy/join input can supply a common login for this invocation.
	if input != nil && input.HasCredentials() {
		*s = *input
		if s.SudoPasswordFile == "" {
			s.SudoPasswordFile = e.SudoPasswordFile
		}
	}
	s = o.Resolve(s)
	// Dropping saved credentials must never turn an SSH target into a local shell.
	s.Remote = s.Remote || configured || e.PasswordFile != "" || e.PrivateKey != ""
	s.RememberCredentials = o.changed(sshPasswordFlag) || o.changed(sshKeyUnlockFlag) || o.changed("sudo-password-file")
	return s
}

func (o SSHFlags) restoreCredentials(host string, s *sshutils.SSH, e *sshEntry) error {
	var err error
	if s.Port == e.Port {
		s.HostKey = e.HostKey
	}
	if s.User != e.User || s.Port != e.Port {
		s.PasswordFile, s.SudoPasswordFile = "", ""
		return nil
	}
	if s.SudoPassword == "" && s.SudoPasswordFile == "" {
		s.SudoPassword, err = decodeCredential(host, "sudoPassword", e.SudoPassword)
		if err != nil {
			return err
		}
	}
	if s.PkFile != e.PrivateKey || s.PrivateKey != "" {
		return nil
	}
	if s.Password == "" && s.PasswordFile == "" && !o.changed(sshKeyFileFlag) {
		s.Password, err = decodeCredential(host, "password", e.Password)
		if err != nil {
			return err
		}
	}
	if s.PkPassword == "" && s.PkFile != "" {
		s.PkPassword, err = decodeCredential(host, "privateKeyPassword", e.KeyPassword)
	}
	return err
}

func (o SSHFlags) readPasswordFiles(host string, s *sshutils.SSH) error {
	if o.changed("sudo-password-file") && s.User != rootUser {
		password, err := sshutils.ReadPasswordFile(o.values.SudoPasswordFile)
		if err != nil {
			return fmt.Errorf("read sudo password for %s: %w", host, err)
		}
		s.SudoPassword = password
		s.SudoPasswordFile = ""
	}

	if s.PkFile != "" && s.PasswordFile != "" {
		return fmt.Errorf("%s: choose privateKey or passwordFile for %s", sshPath(), host)
	}
	if s.PasswordFile != "" {
		var err error
		s.Password, err = sshutils.ReadPasswordFile(s.PasswordFile)
		if err != nil {
			return fmt.Errorf("read SSH password for %s: %w", host, err)
		}
	}
	return nil
}

// SaveSSH stores only the selected hosts, preserving the other entries and defaults.
func SaveSSH(hosts []string, targets map[string]*sshutils.SSH) error {
	// Lock the directory across read-modify-rename. The YAML inode changes on each save.
	dir := filepath.Dir(sshPath())
	if err := os.MkdirAll(dir, configDirMode); err != nil {
		return err
	}
	lock, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	if lockErr := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); lockErr != nil {
		return lockErr
	}
	cfg, err := readSSHFile()
	if err != nil {
		return err
	}
	changed := false
	for _, host := range hosts {
		s := targets[host]
		if s == nil {
			return fmt.Errorf("missing SSH settings for %s", host)
		}
		e, entryErr := savedEntry(host, s)
		if entryErr != nil {
			return entryErr
		}
		// Leave inherited defaults and hand-written entries alone when unchanged.
		if cfg.effective(host) == e {
			continue
		}
		cfg.Hosts[host] = e
		changed = true
	}
	if !changed {
		return nil
	}
	return writePrivateYAML(sshPath(), cfg)
}

func savedEntry(host string, s *sshutils.SSH) (sshEntry, error) {
	var err error
	e := sshEntry{User: s.User, Port: s.Port, PrivateKey: s.PkFile, PasswordFile: s.PasswordFile, SudoPasswordFile: s.SudoPasswordFile}
	if sshutils.SSHToCmd(s, host) {
		e = sshEntry{Connection: localConnection}
	} else if e.PrivateKey == "" && e.PasswordFile == "" {
		// Password logins must not inherit a default private key.
		e.Connection = sshConnection
	}
	for _, field := range []*string{&e.PrivateKey, &e.PasswordFile, &e.SudoPasswordFile} {
		if *field != "" {
			*field, err = filepath.Abs(*field)
			if err != nil {
				return sshEntry{}, err
			}
		}
	}
	if e.Connection != localConnection {
		if s.PasswordFile == "" && s.PrivateKey == "" {
			e.Password = base64.StdEncoding.EncodeToString([]byte(s.Password))
		}
		if e.PrivateKey != "" {
			e.KeyPassword = base64.StdEncoding.EncodeToString([]byte(s.PkPassword))
		}
		if s.SudoPasswordFile == "" {
			e.SudoPassword = base64.StdEncoding.EncodeToString([]byte(s.SudoPassword))
		}
		e.HostKey = s.HostKey
	}
	return e, nil
}
