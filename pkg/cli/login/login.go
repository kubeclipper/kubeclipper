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

package login

import (
	"context"
	"fmt"
	"os"

	"github.com/kubeclipper/kubeclipper/pkg/cli/config"

	"github.com/spf13/cobra"

	"golang.org/x/term"

	"github.com/kubeclipper/kubeclipper/cmd/kcctl/app/options"
	"github.com/kubeclipper/kubeclipper/pkg/cli/utils"
	"github.com/kubeclipper/kubeclipper/pkg/simple/client/kc"
)

const (
	longDescription = `Log in to KubeClipper and save the session in ~/.kc/config.`
	loginExample    = `  # Prompt for a password
  kcctl login --host https://127.0.0.1 --username admin`
)

type LoginOptions struct {
	options.IOStreams
	Username string
	Password string
	Host     string
	CAFile   string
}

func NewLoginOptions(streams options.IOStreams) *LoginOptions {
	return &LoginOptions{IOStreams: streams}
}

func NewCmdLogin(streams options.IOStreams) *cobra.Command {
	o := NewLoginOptions(streams)
	cmd := &cobra.Command{
		Use:                   "login --host URL --username USER [flags]",
		DisableFlagsInUseLine: true,
		Short:                 "Log in to the KubeClipper server",
		Long:                  longDescription,
		Example:               loginExample,
		Args:                  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.ValidateArgs(cmd, args); err != nil {
				return err
			}
			return o.RunLogin(cmd.Context())
		},
	}

	cmd.Flags().StringVarP(&o.Username, "username", "u", o.Username, "Username")
	cmd.Flags().StringVarP(&o.Password, "password", "p", o.Password, "Password (prompted if omitted)")
	cmd.Flags().StringVarP(&o.Host, "host", "H", o.Host, "KubeClipper server URL")
	cmd.Flags().StringVar(&o.CAFile, "certificate-authority", "", "Trusted PEM CA bundle for the platform API")
	_ = cmd.MarkFlagRequired("host")
	_ = cmd.MarkFlagRequired("username")
	return cmd
}

func (l *LoginOptions) ValidateArgs(cmd *cobra.Command, _ []string) error {
	if l.Host == "" {
		return utils.UsageErrorf(cmd, "--host must be valid")
	}
	if l.Username == "" {
		return utils.UsageErrorf(cmd, "--username must be valid")
	}
	if l.Password != "" {
		_, _ = fmt.Fprintf(l.ErrOut, "WARNING! Using --password via the CLI is insecure.\n")
	}
	return nil
}

func (l *LoginOptions) RunLogin(ctx context.Context) error {
	if l.Password == "" {
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			return fmt.Errorf("password required without a terminal, use --password")
		}

		_, _ = fmt.Fprintf(l.Out, "Please input password for user %s: ", l.Username)
		pBytes, err := term.ReadPassword(int(os.Stdin.Fd()))
		if err != nil {
			return err
		}
		l.Password = string(pBytes)
		_, _ = fmt.Fprintf(l.Out, "\n")
	}
	var ca []byte
	var err error
	opts := []kc.Opt{kc.WithEndpoint(l.Host)}
	if l.CAFile != "" {
		ca, err = os.ReadFile(l.CAFile)
		if err != nil {
			return err
		}
		opts = append(opts, kc.WithCAData(ca))
	}
	c, err := kc.NewClientWithOpts(opts...)
	if err != nil {
		return err
	}

	resp, err := c.Login(ctx, kc.LoginRequest{
		Username: l.Username,
		Password: l.Password,
	})
	if err != nil {
		return err
	}
	cfg, err := config.TryLoadFromFile(options.DefaultConfigPath)
	if err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		cfg = config.New()
	}
	newCfg := &config.Config{
		Servers: map[string]*config.Server{
			"default": {
				Server:                   l.Host,
				CertificateAuthorityData: ca,
			},
		},
		AuthInfos: map[string]*config.AuthInfo{
			l.Username: {
				Token: resp.AccessToken,
			},
		},
		CurrentContext: fmt.Sprintf("%s@default", l.Username),
		Contexts: map[string]*config.Context{
			fmt.Sprintf("%s@default", l.Username): {
				AuthInfo: l.Username,
				Server:   "default",
			},
		},
	}

	cfg.Merge(newCfg)

	return cfg.Dump()
}
