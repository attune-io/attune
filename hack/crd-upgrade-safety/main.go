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

// Command crd-upgrade-safety compares two directories of CRD manifests
// and exits non-zero when the new directory would make OLM hold an upgrade.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/attune-io/attune/internal/manifests"
)

func main() {
	if err := run(); err != nil {
		_, _ = os.Stderr.WriteString(err.Error() + "\n")
		os.Exit(1)
	}
}

func run() error {
	oldDir := flag.String("old", "", "directory of CRD manifests already installed")
	newDir := flag.String("new", "", "directory of CRD manifests in the new bundle")
	flag.Parse()
	if *oldDir == "" || *newDir == "" {
		return fmt.Errorf("both -old and -new are required")
	}
	return manifests.CheckCRDUpgradeDirs(*oldDir, *newDir)
}
