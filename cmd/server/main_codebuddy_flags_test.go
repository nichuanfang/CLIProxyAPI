package main

import (
	"flag"
	"testing"
)

func TestCodeBuddyFlagSurvivesSharedRegistration(t *testing.T) {
	fs := flag.NewFlagSet("codebuddy", flag.ContinueOnError)
	opts := newDiscardServerFlagPointers()
	registerServerFlags(fs, opts)
	if err := fs.Parse([]string{"--codebuddy-login"}); err != nil {
		t.Fatal(err)
	}
	if !*opts.codebuddyLogin {
		t.Fatal("CodeBuddy login flag was not registered")
	}
	if !argvEnablesBoolFlag([]string{"--codebuddy-login", "--discover-json"}, "discover-json") {
		t.Fatal("CodeBuddy login must remain a boolean flag during pre-scanning")
	}
}
