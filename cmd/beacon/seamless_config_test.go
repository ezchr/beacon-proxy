package main

import (
	"os"
	"strings"
	"testing"
)

func TestSeamlessConfigDefaultsAndRollback(t *testing.T) {
	inDir(t)
	for _, value := range []string{"", "true", "false"} {
		body := "[servers]\nlobby = \"127.0.0.1:19133\"\n[advanced]\n"
		if value != "" {
			body += "seamless-switches = " + value + "\n"
		}
		if err := os.WriteFile(tomlConfigFile, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadBeaconConfig()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.SeamlessSwitches != (value != "false") { // on unless set false
			t.Fatalf("value=%q enabled=%t", value, cfg.SeamlessSwitches)
		}
	}
	v := defaultTemplateValues()
	if !strings.Contains(renderTOML(v), "seamless-switches = true") {
		t.Fatal("default template does not enable the feature")
	}
}
