/*
 * Copyright 2026 KubeClipper Authors.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *     http://www.apache.org/licenses/LICENSE-2.0
 */

// Command release-lock captures qualification evidence once. Release jobs
// must only verify the approved bytes, never regenerate them.
package main

import (
	"flag"
	"log"
	"os"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"
	"sigs.k8s.io/yaml"

	"github.com/kubeclipper/kubeclipper/pkg/delivery/releasemanifest"
)

func main() {
	input := flag.String("manifest", "", "assembled release manifest")
	verify := flag.String("verify-lock", "", "validate an existing release lock without accessing a registry")
	flag.Parse()
	if *input == "" {
		log.Fatal("--manifest is required")
	}
	m, err := releasemanifest.Load(*input)
	if err != nil {
		log.Fatal(err)
	}
	if *verify != "" {
		data, err := os.ReadFile(*verify)
		if err != nil {
			log.Fatal(err)
		}
		if err = m.BindLock(data); err != nil {
			log.Fatal(err)
		}
		return
	}
	lock, err := m.Qualify([]crane.Option{crane.WithAuthFromKeychain(authn.DefaultKeychain)})
	if err != nil {
		log.Fatal(err)
	}
	data, err := yaml.Marshal(lock)
	if err != nil {
		log.Fatal(err)
	}
	embedded, err := releasemanifest.Load("")
	if err != nil {
		log.Fatal(err)
	}
	if err = embedded.BindLock(data); err != nil {
		log.Fatal(err)
	}
	if _, err = os.Stdout.Write(data); err != nil {
		log.Fatal(err)
	}
}
