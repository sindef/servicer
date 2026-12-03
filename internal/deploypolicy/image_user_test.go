package deploypolicy

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// components are the image suffixes this repository builds with a
// Containerfile.<component> file.
var components = []string{"manager", "bff", "syncer", "web", "tools"}

// nonRootBaseUID is the uid implied by the distroless :nonroot images. Those
// images ship no USER instruction of their own because the tag pins the user.
const nonRootBaseUID int64 = 65532

var userDirective = regexp.MustCompile(`(?i)^USER\s+(.+)$`)

type objectMeta struct {
	Name string `json:"name"`
}

type containerSecurityContext struct {
	RunAsUser    *int64 `json:"runAsUser"`
	RunAsNonRoot *bool  `json:"runAsNonRoot"`
}

type podSecurityContext struct {
	RunAsUser    *int64 `json:"runAsUser"`
	RunAsNonRoot *bool  `json:"runAsNonRoot"`
}

type container struct {
	Name            string                   `json:"name"`
	Image           string                   `json:"image"`
	SecurityContext containerSecurityContext `json:"securityContext"`
}

type podSpec struct {
	SecurityContext podSecurityContext `json:"securityContext"`
	Containers      []container        `json:"containers"`
	InitContainers  []container        `json:"initContainers"`
}

type workload struct {
	Kind     string     `json:"kind"`
	Metadata objectMeta `json:"metadata"`
	Spec     struct {
		Template struct {
			Spec podSpec `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
}

// imageUser is the user an image runs as when the pod does not override it.
type imageUser struct {
	UID   int64
	Known bool
	// Detail explains where UID came from, or why it is unknown.
	Detail string
}

func splitDocuments(content string) []string {
	var documents []string
	var current strings.Builder
	flush := func() {
		document := strings.TrimSpace(current.String())
		if document != "" && document != "---" {
			documents = append(documents, document)
		}
		current.Reset()
	}
	for _, line := range strings.Split(content, "\n") {
		if strings.TrimSpace(line) == "---" {
			flush()
			continue
		}
		current.WriteString(line)
		current.WriteString("\n")
	}
	flush()
	return documents
}

func isWorkloadKind(kind string) bool {
	switch kind {
	case "Deployment", "StatefulSet", "DaemonSet", "Job", "CronJob", "ReplicaSet", "Pod":
		return true
	default:
		return false
	}
}

// imageRefName returns the last path element of an image reference without its
// tag or digest, e.g. ghcr.io/sindef/servicer-web:v0.1.0 -> servicer-web.
func imageRefName(image string) string {
	ref := image
	if index := strings.Index(ref, "@"); index >= 0 {
		ref = ref[:index]
	}
	if index := strings.LastIndex(ref, ":"); index > strings.LastIndex(ref, "/") {
		ref = ref[:index]
	}
	return ref[strings.LastIndex(ref, "/")+1:]
}

// containerfileForImage returns the Containerfile that builds image, or "" when
// the image comes from somewhere else.
func containerfileForImage(repoRoot, image string) string {
	name := imageRefName(image)
	for _, component := range components {
		if name != component && !strings.HasSuffix(name, "-"+component) {
			continue
		}
		path := filepath.Join(repoRoot, "Containerfile."+component)
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}

// containerfileUser resolves the user the image built by containerfile runs as:
// the USER directive of the final stage, or the uid implied by a distroless
// :nonroot base image.
func containerfileUser(containerfile string) (imageUser, error) {
	data, err := os.ReadFile(containerfile)
	if err != nil {
		return imageUser{}, err
	}

	var base, user string
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Fields(trimmed)
		switch strings.ToUpper(fields[0]) {
		case "FROM":
			// Entering a new stage resets whatever the previous stage set.
			base, user = trimmed, ""
		case "USER":
			if match := userDirective.FindStringSubmatch(trimmed); match != nil {
				user = strings.TrimSpace(match[1])
			}
		}
	}

	if user != "" {
		uidField, _, _ := strings.Cut(user, ":")
		uid, err := strconv.ParseInt(uidField, 10, 64)
		if err != nil {
			return imageUser{}, fmt.Errorf(
				"%s: USER %q is not numeric, so the kubelet cannot verify runAsNonRoot",
				filepath.Base(containerfile), user,
			)
		}
		return imageUser{
			UID:    uid,
			Known:  true,
			Detail: fmt.Sprintf("%s sets USER %s", filepath.Base(containerfile), user),
		}, nil
	}

	if strings.Contains(base, ":nonroot") {
		return imageUser{
			UID:    nonRootBaseUID,
			Known:  true,
			Detail: fmt.Sprintf("%s builds FROM a distroless :nonroot base", filepath.Base(containerfile)),
		}, nil
	}

	return imageUser{Detail: fmt.Sprintf("%s sets no USER and its base image defaults to root", filepath.Base(containerfile))}, nil
}

func effectiveRunAsNonRoot(pod podSecurityContext, ctr container) bool {
	if ctr.SecurityContext.RunAsNonRoot != nil {
		return *ctr.SecurityContext.RunAsNonRoot
	}
	if pod.RunAsNonRoot != nil {
		return *pod.RunAsNonRoot
	}
	return false
}

func effectiveRunAsUser(pod podSecurityContext, ctr container) *int64 {
	if ctr.SecurityContext.RunAsUser != nil {
		return ctr.SecurityContext.RunAsUser
	}
	return pod.RunAsUser
}

// checkDeployUsers reports every container in deploy/ that requires a non-root
// user while its image still runs as root, and returns how many containers it
// inspected so a caller can reject a vacuous check.
func checkDeployUsers(repoRoot string) (int, []string, error) {
	files, err := filepath.Glob(filepath.Join(repoRoot, "deploy", "*.yaml"))
	if err != nil {
		return 0, nil, fmt.Errorf("list deploy manifests: %w", err)
	}
	sort.Strings(files)

	checked := 0
	var violations []string
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return checked, violations, fmt.Errorf("read %s: %w", file, err)
		}
		for _, document := range splitDocuments(string(data)) {
			var object workload
			if err := yaml.Unmarshal([]byte(document), &object); err != nil {
				return checked, violations, fmt.Errorf("parse %s: %w", filepath.Base(file), err)
			}
			if !isWorkloadKind(object.Kind) {
				continue
			}
			pod := object.Spec.Template.Spec
			containers := append(append([]container{}, pod.InitContainers...), pod.Containers...)
			for _, ctr := range containers {
				if !effectiveRunAsNonRoot(pod.SecurityContext, ctr) {
					continue
				}
				checked++
				location := fmt.Sprintf("%s %s container %q", object.Kind, object.Metadata.Name, ctr.Name)
				manifestUID := effectiveRunAsUser(pod.SecurityContext, ctr)

				image := imageUser{Detail: "the image is not built by this repository"}
				if containerfile := containerfileForImage(repoRoot, ctr.Image); containerfile != "" {
					image, err = containerfileUser(containerfile)
					if err != nil {
						violations = append(violations, fmt.Sprintf("%s: %v", location, err))
						continue
					}
				}

				switch {
				case manifestUID != nil:
					if *manifestUID == 0 {
						violations = append(violations, fmt.Sprintf(
							"%s: sets runAsUser 0 while runAsNonRoot is true", location,
						))
						continue
					}
					if image.Known && image.UID != *manifestUID {
						violations = append(violations, fmt.Sprintf(
							"%s: manifest pins runAsUser %d but %s runs as %d",
							location, *manifestUID, image.Detail, image.UID,
						))
					}
				case !image.Known:
					violations = append(violations, fmt.Sprintf(
						"%s: sets runAsNonRoot but no runAsUser, and %s; the kubelet refuses the pod",
						location, image.Detail,
					))
				case image.UID == 0:
					violations = append(violations, fmt.Sprintf(
						"%s: sets runAsNonRoot but %s runs as root; the kubelet refuses the pod",
						location, image.Detail,
					))
				}
			}
		}
	}
	return checked, violations, nil
}

// TestRunAsNonRootMatchesImageUser fails when a production pod requires a
// non-root user but its image runs as root. The kubelet rejects such a pod with
// "container has runAsNonRoot and image will run as root", so the workload never
// reaches Ready. This is the gate that catches an image losing its USER line or
// a new root-based image landing in deploy/.
func TestRunAsNonRootMatchesImageUser(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}

	checked, violations, err := checkDeployUsers(repoRoot)
	if err != nil {
		t.Fatalf("check deploy manifests: %v", err)
	}
	for _, violation := range violations {
		t.Error(violation)
	}
	if checked == 0 {
		t.Fatal("no container in deploy/ sets runAsNonRoot; the check would be vacuous")
	}
}

// TestCheckDeployUsersRejectsRootImage pins the web deployment regression: an
// nginx image without a USER line under runAsNonRoot never leaves
// CreateContainerConfigError, and the same manifest passes once the image owns
// the directories nginx writes and declares its uid.
func TestCheckDeployUsersRejectsRootImage(t *testing.T) {
	const manifest = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  template:
    spec:
      securityContext:
        runAsNonRoot: true
      containers:
        - name: web
          image: ghcr.io/sindef/servicer-web:v0.1.0
`
	const rootImage = "FROM nginx:1.31-alpine@sha256:abc\n\nEXPOSE 8080\n"
	const nonRootImage = "FROM nginx:1.31-alpine@sha256:abc\n\nRUN chown -R 101:101 /etc/nginx/conf.d /var/cache/nginx /var/run\n\nUSER 101:101\n"

	tests := []struct {
		name          string
		containerfile string
		wantViolation string
	}{
		{name: "root image is rejected", containerfile: rootImage, wantViolation: "defaults to root"},
		{name: "non-root image is accepted", containerfile: nonRootImage},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, "deploy"), 0o755); err != nil {
				t.Fatalf("create deploy dir: %v", err)
			}
			if err := os.WriteFile(filepath.Join(root, "deploy", "web.yaml"), []byte(manifest), 0o600); err != nil {
				t.Fatalf("write manifest: %v", err)
			}
			if err := os.WriteFile(filepath.Join(root, "Containerfile.web"), []byte(test.containerfile), 0o600); err != nil {
				t.Fatalf("write Containerfile: %v", err)
			}

			checked, violations, err := checkDeployUsers(root)
			if err != nil {
				t.Fatalf("checkDeployUsers() error = %v", err)
			}
			if checked != 1 {
				t.Fatalf("checked = %d, want 1", checked)
			}
			if test.wantViolation == "" {
				if len(violations) != 0 {
					t.Fatalf("violations = %v, want none", violations)
				}
				return
			}
			if len(violations) != 1 || !strings.Contains(violations[0], test.wantViolation) {
				t.Fatalf("violations = %v, want one containing %q", violations, test.wantViolation)
			}
		})
	}
}

// TestContainerfileUser pins the resolution rules the check above relies on,
// including the root-run nginx image that broke the web deployment.
func TestContainerfileUser(t *testing.T) {
	tests := []struct {
		name          string
		containerfile string
		wantUID       int64
		wantKnown     bool
		wantErr       bool
	}{
		{
			name:          "root base image without USER",
			containerfile: "FROM nginx:1.31-alpine@sha256:abc\n\nEXPOSE 8080\n",
			wantKnown:     false,
		},
		{
			name:          "numeric USER with group",
			containerfile: "FROM nginx:1.31-alpine\nUSER 101:101\n",
			wantUID:       101,
			wantKnown:     true,
		},
		{
			name:          "USER 0 is still root",
			containerfile: "FROM alpine:3.24\nUSER 0\n",
			wantUID:       0,
			wantKnown:     true,
		},
		{
			name:          "builder stage USER does not leak into the runtime stage",
			containerfile: "FROM node:26-alpine AS builder\nUSER node\n\nFROM nginx:1.31-alpine\nEXPOSE 8080\n",
			wantKnown:     false,
		},
		{
			name:          "distroless nonroot tag",
			containerfile: "FROM gcr.io/distroless/static-debian12:nonroot@sha256:abc\n\nENTRYPOINT [\"/bff\"]\n",
			wantUID:       nonRootBaseUID,
			wantKnown:     true,
		},
		{
			name:          "named user is unverifiable",
			containerfile: "FROM nginx:1.31-alpine\nUSER nginx\n",
			wantErr:       true,
		},
	}

	dir := t.TempDir()
	for index, test := range tests {
		path := filepath.Join(dir, fmt.Sprintf("Containerfile.%d", index))
		if err := os.WriteFile(path, []byte(test.containerfile), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
		t.Run(test.name, func(t *testing.T) {
			got, err := containerfileUser(path)
			if test.wantErr {
				if err == nil {
					t.Fatalf("containerfileUser() = %+v, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("containerfileUser() error = %v", err)
			}
			if got.Known != test.wantKnown {
				t.Fatalf("Known = %v, want %v (%s)", got.Known, test.wantKnown, got.Detail)
			}
			if got.UID != test.wantUID {
				t.Fatalf("UID = %d, want %d", got.UID, test.wantUID)
			}
		})
	}
}

func TestContainerfileForImage(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve repository root: %v", err)
	}
	tests := map[string]string{
		"ghcr.io/sindef/servicer-web:v0.1.0":           "Containerfile.web",
		"ghcr.io/sindef/servicer-manager:v0.1.0":       "Containerfile.manager",
		"ghcr.io/sindef/servicer-bff:v0.1.0":           "Containerfile.bff",
		"registry.example.com/servicer-web@sha256:abc": "Containerfile.web",
		"docker.io/library/nginx:1.31-alpine":          "",
	}
	for image, want := range tests {
		got := containerfileForImage(repoRoot, image)
		if want == "" {
			if got != "" {
				t.Errorf("containerfileForImage(%q) = %q, want no Containerfile", image, got)
			}
			continue
		}
		if filepath.Base(got) != want {
			t.Errorf("containerfileForImage(%q) = %q, want %q", image, got, want)
		}
	}
}
