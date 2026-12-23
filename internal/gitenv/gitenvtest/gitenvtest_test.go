package gitenvtest

import (
	"os"
	"testing"
)

func TestDropInjectedConfig(t *testing.T) {
	for k, v := range map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "remote.origin.pushurl", "GIT_CONFIG_VALUE_0": "disabled://",
		"GIT_CONFIG_PARAMETERS": "'a.b=c'", "GIT_CONFIG_GLOBAL": "/keep"} {
		t.Setenv(k, v)
	}
	DropInjectedConfig()
	for _, k := range []string{"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0", "GIT_CONFIG_PARAMETERS"} {
		if _, ok := os.LookupEnv(k); ok {
			t.Errorf("%s is still set", k)
		}
	}
	if os.Getenv("GIT_CONFIG_GLOBAL") != "/keep" {
		t.Error("GIT_CONFIG_GLOBAL changed")
	}
}
