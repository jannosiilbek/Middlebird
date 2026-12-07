package service

import (
	"strings"
	"testing"
)

func TestPlist(t *testing.T) {
	p := Agent{Binary: "/Users/me/middlebird & co/bin/middlebird", Args: []string{"--config", "/x.yaml"}, LogPath: "/Users/me/.middlebird/serve.log",
		Env: map[string]string{"MIDDLEBIRD_HOME": "/Users/me/.middlebird"}}.Plist()
	for _, want := range []string{
		"<string>dev.middlebird.serve</string>",
		"<string>/Users/me/middlebird &amp; co/bin/middlebird</string>\n\t\t<string>serve</string>\n\t\t<string>--config</string>",
		"<key>MIDDLEBIRD_HOME</key>\n\t\t<string>/Users/me/.middlebird</string>\n\t\t<key>PATH</key>",
		"<key>KeepAlive</key>\n\t<true/>", "<key>StandardErrorPath</key>\n\t<string>/Users/me/.middlebird/serve.log</string>",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("plist lacks %q:\n%s", want, p)
		}
	}
}

func TestParsePrint(t *testing.T) {
	out := "gui/501/dev.middlebird.serve = {\n\tactive count = 1\n\tstate = running\n\tpid = 4242\n\tlast exit code = (never exited)\n}"
	s := parsePrint(State{}, out)
	if !s.Loaded || !s.Running || s.PID != 4242 || s.LastExit != "(never exited)" {
		t.Errorf("state = %+v", s)
	}
	if s := parsePrint(State{}, "state = not running\nlast exit code = 1"); s.Running || s.LastExit != "1" {
		t.Errorf("stopped = %+v", s)
	}
}
