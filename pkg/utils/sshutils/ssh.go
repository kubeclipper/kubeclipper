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
	"context"
	"crypto/x509"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/pkg/errors"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

var (
	ErrLoginPassword = errors.New("SSH password authentication failed")
	ErrKeyPassword   = errors.New("private key passphrase missing or incorrect")
)

type SSH struct {
	HostKey string `json:"-" yaml:"-"`
	// The preflight uses a private copy, then retains the fingerprint for later logins.
	RememberCredentials bool `json:"-" yaml:"-"`
	RecordHostKey       bool `json:"-" yaml:"-"`
	// Batch execution resolves credentials before opening a connection or file stream.
	targets      map[string]*SSH
	PasswordFile string `json:"-" yaml:"-"`
	Remote       bool   `json:"-" yaml:"-"`
	// SudoPassword is populated by the interactive precheck, never serialized or used for SSH login.
	SudoPassword     string `json:"-" yaml:"-"`
	SudoPasswordFile string `json:"-" yaml:"-"`

	User              string         `json:"user" yaml:"user,omitempty"`
	Password          string         `json:"password" yaml:"password,omitempty"`
	Port              int            `json:"port" yaml:"port,omitempty"`
	PkFile            string         `json:"pkFile" yaml:"pkFile,omitempty"`
	PrivateKey        string         `json:"privateKey" yaml:"privateKey,omitempty"`
	PkPassword        string         `json:"pkPassword" yaml:"pkPassword,omitempty"`
	ConnectionTimeout *time.Duration `json:"connectionTimeout,omitempty" yaml:"connectionTimeout,omitempty"`
}

func ForHosts(targets map[string]*SSH) *SSH { return &SSH{targets: targets} }

func (s *SSH) ForHost(host string) *SSH {
	if s != nil && s.targets != nil {
		if target := s.targets[host]; target != nil {
			return target
		}
		return &SSH{Remote: true}
	}
	return s
}

func NewSSH() *SSH {
	return &SSH{
		User: "root",
		Port: 22,
	}
}

func (ss *SSH) NewClient(host string) (*ssh.Client, error) {
	return ss.connect(host)
}

// Resolve key material and defaults on a copy. Multiple hosts share the caller’s SSH settings.
func (shared *SSH) connect(host string) (*ssh.Client, error) {
	return shared.connectContext(context.Background(), host)
}

func (shared *SSH) connectContext(ctx context.Context, host string) (*ssh.Client, error) {
	shared = shared.ForHost(host)
	if shared == nil || !shared.HasCredentials() {
		return nil, fmt.Errorf("node %s requires SSH credentials", host)
	}
	if err := shared.ValidateTarget(host); err != nil {
		return nil, err
	}
	ss := *shared
	auth, err := ss.loginMethods()
	if err != nil {
		return nil, err
	}
	// Use the SSH library's default cipher negotiation.
	timeout := time.Minute
	if ss.ConnectionTimeout != nil && *ss.ConnectionTimeout > 0 {
		timeout = *ss.ConnectionTimeout
	}
	cb, err := shared.hostKeyCallback()
	if err != nil {
		return nil, err
	}
	clientConfig := &ssh.ClientConfig{User: ss.User, Auth: auth, Timeout: timeout, HostKeyCallback: cb}
	addr := ss.addrReformat(host)
	// Bound the handshake as well as the TCP dial. A peer can accept a
	// connection without ever sending its SSH banner.
	dialCtx, cancel := context.WithTimeout(ctx, clientConfig.Timeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(dialCtx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(dialCtx, func() { _ = conn.Close() })
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, clientConfig)
	if !stop() || dialCtx.Err() != nil {
		_ = conn.Close()
		return nil, dialCtx.Err()
	}
	if err != nil {
		if strings.Contains(err.Error(), "ssh: handshake failed: ssh: unable to authenticate") {
			if ss.Password != "" && strings.Contains(err.Error(), " password]") {
				return nil, ErrLoginPassword
			}
			err = fmt.Errorf("SSH authentication failed for %s@%s; check user and authorized keys", ss.User, host)
		}
		return nil, err
	}
	return ssh.NewClient(c, chans, reqs), nil
}

func (ss *SSH) loginMethods() ([]ssh.AuthMethod, error) {
	key := ss.PrivateKey
	if ss.PkFile != "" {
		pkData, err := os.ReadFile(ss.PkFile)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, fmt.Errorf("privatekey %s not exists", ss.PkFile)
			}
			return nil, errors.WithMessage(err, "read private key")
		}
		key = string(pkData)
	}
	auth, err := ss.sshAuthMethod(ss.Password, key, ss.PkPassword)
	if err != nil {
		if strings.Contains(err.Error(), "ssh: no key found") {
			return nil, fmt.Errorf("privatekey %s invalid", ss.PkFile)
		}
		var missing *ssh.PassphraseMissingError
		if errors.Is(err, x509.IncorrectPasswordError) || errors.As(err, &missing) {
			return nil, fmt.Errorf("%s: %w", ss.PkFile, ErrKeyPassword)
		}
		return nil, errors.WithMessage(err, "get auth method")
	}
	return auth, nil
}

func (ss *SSH) hostKeyCallback() (ssh.HostKeyCallback, error) {
	var verify ssh.HostKeyCallback
	if file := os.Getenv("KC_SSH_KNOWN_HOSTS"); file != "" {
		var err error
		verify, err = knownhosts.New(file)
		if err != nil {
			return nil, fmt.Errorf("read KC_SSH_KNOWN_HOSTS: %w", err)
		}
	}
	return func(name string, addr net.Addr, key ssh.PublicKey) error {
		if verify != nil {
			if err := verify(name, addr, key); err != nil {
				return err
			}
		}
		fingerprint := ssh.FingerprintSHA256(key)
		if ss.HostKey != "" && fingerprint != ss.HostKey {
			return fmt.Errorf("SSH host key changed on %s; verify the host before updating ssh.yaml", name)
		}
		// Pin the first observed key for the remaining connections after preflight.
		if ss.RecordHostKey && ss.HostKey == "" {
			ss.HostKey = fingerprint
		}
		return nil
	}, nil
}

func (ss *SSH) addrReformat(host string) string {
	if net.ParseIP(host) != nil || !strings.Contains(host, ":") {
		return net.JoinHostPort(host, fmt.Sprint(ss.Port))
	}
	return host
}

func (ss *SSH) sshAuthMethod(passwd, pkData, pkPasswd string) ([]ssh.AuthMethod, error) {
	auth := make([]ssh.AuthMethod, 0)
	if pkData != "" {
		am, err := ss.sshPrivateKeyMethod([]byte(pkData), pkPasswd)
		if err != nil {
			return nil, err
		}
		auth = append(auth, am)
	}
	if passwd != "" {
		auth = append(auth, ss.sshPasswordMethod(passwd))
	}
	return auth, nil
}

func (ss *SSH) sshPrivateKeyMethod(pkData []byte, pkPassword string) (am ssh.AuthMethod, err error) {
	var pk ssh.Signer
	if pkPassword == "" {
		pk, err = ssh.ParsePrivateKey(pkData)
		if err != nil {
			return nil, err
		}
	} else {
		bufPwd := []byte(pkPassword)
		pk, err = ssh.ParsePrivateKeyWithPassphrase(pkData, bufPwd)
		if err != nil {
			return nil, err
		}
	}
	return ssh.PublicKeys(pk), nil
}

func (ss *SSH) sshPasswordMethod(passwd string) ssh.AuthMethod {
	return ssh.Password(passwd)
}
