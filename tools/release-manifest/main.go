/*
 * Copyright 2026 KubeClipper Authors.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *     http://www.apache.org/licenses/LICENSE-2.0
 */

// Command release-manifest prints the validated registry or selected artifacts.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
)

func main() {
	log.SetFlags(0)
	arch := flag.String("arch", releasemanifest.ArchAll, "amd64, arm64 or all")
	registry := flag.Bool("registry", false, "print only the registry prefix")
	flag.Parse()
	if flag.NArg() != 1 {
		log.Fatal("expected a release manifest path")
	}
	m, err := releasemanifest.Load(flag.Arg(0))
	if err != nil {
		log.Fatal(err)
	}
	if *registry {
		fmt.Println(m.Registry)
		return
	}
	artifacts, err := m.SelectedArtifacts(*arch)
	if err != nil {
		log.Fatal(err)
	}
	if err := json.NewEncoder(os.Stdout).Encode(artifacts); err != nil {
		log.Fatal(err)
	}
}
