//go:build integration && gcp

package main

// variantBuildTags builds the CLI binary under test with the tags this test
// binary was compiled with.
const variantBuildTags = "gcp"
