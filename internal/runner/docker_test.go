package runner

import "testing"

// The words are those of docker CLI 29.10.2 in front of an API that answers as
// moby does (qits-5560).
const socketGone = "failed to connect to the docker API at unix:///var/run/docker.sock; check if the path is correct and" +
	" if the daemon is running: dial unix /var/run/docker.sock: connect: no such file or directory"

func TestOnlyDockersOwnWordsMeanAbsent(t *testing.T) {
	const daemon = "Error response from daemon: "
	for _, c := range []struct {
		words string
		want  Answer
	}{
		{daemon + "No such image: registry.example/qits/x:1", AnswerAbsent},
		{daemon + "No such container: x", AnswerAbsent},
		{daemon + "get x: no such volume", AnswerAbsent},
		{daemon + "volume x not found", AnswerAbsent}, // a swarm manager's
		{daemon + "network x not found\nexit status 1", AnswerAbsent},
		{"error: no such object: x", AnswerAbsent},
		{daemon + "invalid reference format: repository name (library/BAD) must be lowercase", AnswerAbsent},

		{socketGone, AnswerNone},
		{"Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?", AnswerNone},
		{"error during connect: Get \"http://x/v1.52/images/x/json\": EOF", AnswerNone},
		{daemon + "context deadline exceeded", AnswerNone},
		{daemon + "removal of container x is already in progress", AnswerNone},

		{daemon + "content digest sha256:aa: not found", AnswerError},
		{daemon + "image with reference x was found but does not provide any platform", AnswerError},
		{daemon + "ambiguous reference", AnswerError},
		{daemon + "remove x: volume is in use - [c1]", AnswerError},
		{daemon + "open /var/lib/docker/image/x: no such file or directory", AnswerError},
		{"", AnswerError},
	} {
		r := DockerResult{ExitCode: 1, Stderr: c.words}
		if got := r.Answer(); got != c.want {
			t.Errorf("%q: want %d, got %d", c.words, c.want, got)
		}
		if Absent(r) != (c.want == AnswerAbsent) {
			t.Errorf("Absent: %q", c.words)
		}
	}
	gone := daemon + "No such image: x"
	for _, r := range []DockerResult{
		{ExitCode: -1, TimedOut: true, Stderr: gone},
		{ExitCode: -1, Stderr: "could not run docker: no such image"},
		{Stderr: gone}, // exit 0
	} {
		if Absent(r) || r.OnlyAbsent() {
			t.Errorf("absent: %+v", r)
		}
	}
}

func TestOnlyAbsentAsksEveryLine(t *testing.T) {
	const gone = "Error response from daemon: No such container: "
	for words, want := range map[string]bool{
		gone + "a\n" + gone + "b\n":                                true,
		gone + "a\n" + socketGone:                                  false,
		gone + "a\nError response from daemon: input/output error": false,
		"": false,
	} {
		if got := (DockerResult{ExitCode: 1, Stdout: "[]", Stderr: words}).OnlyAbsent(); got != want {
			t.Errorf("%q: %v", words, got)
		}
	}
}
