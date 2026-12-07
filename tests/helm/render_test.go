// Package helm_test renders helm/git2 with `helm template` and checks the
// promises the chart makes before anything runs: the gateway is the only
// Ingress, every pod is hardened, git-svc has one replica, no service starts
// before the migrations, and missing secrets stop the render. The kind smoke
// test (helm_smoke.sh) checks the same chart on a running cluster.
package helm_test

import (
	"bytes"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// object is the part of a rendered manifest the checks read.
type object struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		Replicas *int    `yaml:"replicas"`
		Type     string  `yaml:"type"`
		Template podTmpl `yaml:"template"`
		Rules []struct {
			HTTP struct {
				Paths []struct {
					Backend struct {
						Service struct {
							Name string `yaml:"name"`
						} `yaml:"service"`
					} `yaml:"backend"`
				} `yaml:"paths"`
			} `yaml:"http"`
		} `yaml:"rules"`
		PodSelector struct {
			MatchLabels map[string]string `yaml:"matchLabels"`
		} `yaml:"podSelector"`
		Ingress []struct {
			Ports []struct {
				Port int `yaml:"port"`
			} `yaml:"ports"`
			From []struct {
				PodSelector *struct {
					MatchLabels map[string]string `yaml:"matchLabels"`
				} `yaml:"podSelector"`
			} `yaml:"from"`
		} `yaml:"ingress"`
	} `yaml:"spec"`
	StringData map[string]string `yaml:"stringData"`
}

type podTmpl struct {
	Spec struct {
		SecurityContext struct {
			RunAsNonRoot *bool `yaml:"runAsNonRoot"`
		} `yaml:"securityContext"`
		InitContainers []container `yaml:"initContainers"`
		Containers     []container `yaml:"containers"`
	} `yaml:"spec"`
}

type container struct {
	Name            string `yaml:"name"`
	SecurityContext struct {
		AllowPrivilegeEscalation *bool `yaml:"allowPrivilegeEscalation"`
		ReadOnlyRootFilesystem   *bool `yaml:"readOnlyRootFilesystem"`
		Capabilities             struct {
			Drop []string `yaml:"drop"`
		} `yaml:"capabilities"`
	} `yaml:"securityContext"`
	Env []struct {
		Name  string `yaml:"name"`
		Value string `yaml:"value"`
	} `yaml:"env"`
}

// base are the values every check starts from; each test adds its own.
var base = []string{
	"externalURL=http://git2.test",
	"secrets.postgresPassword=0123abcd",
	"secrets.jwtSecret=0123456789abcdef0123456789abcdef",
	"secrets.ciSecretsKey=test-key",
}

func chartDir(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "helm", "git2")
}

// render runs helm template with base plus sets and returns the objects,
// or helm's error output.
func render(t *testing.T, sets ...string) ([]object, string) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is not installed; these checks need it (brew install helm)")
	}
	args := []string{"template", "t", chartDir(t)}
	for _, s := range append(slices.Clone(base), sets...) {
		args = append(args, "--set", s)
	}
	var out, stderr bytes.Buffer
	cmd := exec.Command("helm", args...)
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return nil, stderr.String()
	}
	var objs []object
	dec := yaml.NewDecoder(&out)
	for {
		var o object
		err := dec.Decode(&o)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("decode rendered YAML: %v", err)
		}
		if o.Kind != "" {
			objs = append(objs, o)
		}
	}
	return objs, ""
}

func mustRender(t *testing.T, sets ...string) []object {
	t.Helper()
	objs, errText := render(t, sets...)
	if errText != "" {
		t.Fatalf("helm template failed: %s", errText)
	}
	return objs
}

func find(objs []object, kind, name string) *object {
	for i := range objs {
		if objs[i].Kind == kind && objs[i].Metadata.Name == name {
			return &objs[i]
		}
	}
	return nil
}

func workloads(objs []object) []object {
	var w []object
	for _, o := range objs {
		if o.Kind == "Deployment" || o.Kind == "StatefulSet" || o.Kind == "Job" {
			w = append(w, o)
		}
	}
	return w
}

func TestGatewayIsTheOnlyEntry(t *testing.T) {
	objs := mustRender(t)
	var ingresses []object
	for _, o := range objs {
		if o.Kind == "Ingress" {
			ingresses = append(ingresses, o)
		}
		if o.Kind == "Service" && o.Spec.Type != "" && o.Spec.Type != "ClusterIP" {
			t.Errorf("Service %s is %s by default, want ClusterIP", o.Metadata.Name, o.Spec.Type)
		}
	}
	if len(ingresses) != 1 {
		t.Fatalf("%d Ingresses, want exactly 1", len(ingresses))
	}
	for _, r := range ingresses[0].Spec.Rules {
		for _, p := range r.HTTP.Paths {
			if p.Backend.Service.Name != "t-gateway" {
				t.Errorf("the Ingress routes to %s, want only t-gateway", p.Backend.Service.Name)
			}
		}
	}
}

func TestEveryPodIsHardened(t *testing.T) {
	for _, w := range workloads(mustRender(t)) {
		spec := w.Spec.Template.Spec
		if spec.SecurityContext.RunAsNonRoot == nil || !*spec.SecurityContext.RunAsNonRoot {
			t.Errorf("%s %s: pod without runAsNonRoot", w.Kind, w.Metadata.Name)
		}
		for _, c := range append(slices.Clone(spec.InitContainers), spec.Containers...) {
			sc := c.SecurityContext
			if sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
				t.Errorf("%s/%s: root file system is writable", w.Metadata.Name, c.Name)
			}
			if sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
				t.Errorf("%s/%s: privilege escalation allowed", w.Metadata.Name, c.Name)
			}
			if !slices.Equal(sc.Capabilities.Drop, []string{"ALL"}) {
				t.Errorf("%s/%s: capabilities not dropped: %v", w.Metadata.Name, c.Name, sc.Capabilities.Drop)
			}
		}
	}
}

func TestGitSvcHasOneReplica(t *testing.T) {
	sts := find(mustRender(t), "StatefulSet", "t-git-svc")
	if sts == nil || sts.Spec.Replicas == nil || *sts.Spec.Replicas != 1 {
		t.Fatalf("git-svc StatefulSet: %+v, want replicas 1", sts)
	}
}

func TestServicesWaitForMigrations(t *testing.T) {
	objs := mustRender(t)
	for _, name := range []string{"t-git2", "t-gateway", "t-git-svc", "t-ci-svc"} {
		var w *object
		for _, kind := range []string{"Deployment", "StatefulSet"} {
			if w = find(objs, kind, name); w != nil {
				break
			}
		}
		if w == nil {
			t.Fatalf("no workload %s", name)
		}
		if !slices.ContainsFunc(w.Spec.Template.Spec.InitContainers, func(c container) bool { return c.Name == "wait-for-migrations" }) {
			t.Errorf("%s starts without waiting for the migrations", name)
		}
	}
}

// Smart HTTP (9080) trusts X-Git2-User-Id from any caller, so only the
// gateway may reach it.
func TestOnlyTheGatewayReachesSmartHTTP(t *testing.T) {
	np := find(mustRender(t), "NetworkPolicy", "t-git-svc")
	if np == nil {
		t.Fatal("no NetworkPolicy for git-svc")
	}
	found := false
	for _, rule := range np.Spec.Ingress {
		if len(rule.Ports) != 1 || rule.Ports[0].Port != 9080 {
			continue
		}
		found = true
		if len(rule.From) != 1 || rule.From[0].PodSelector == nil ||
			rule.From[0].PodSelector.MatchLabels["app.kubernetes.io/component"] != "gateway" {
			t.Errorf("9080 is open to %+v, want the gateway only", rule.From)
		}
	}
	if !found {
		t.Error("no rule for 9080")
	}
}

func TestRenderRefusesWithoutSecrets(t *testing.T) {
	cases := []struct {
		name string
		sets []string
		want string
	}{
		{"no JWT secret", []string{"secrets.jwtSecret="}, "secrets.jwtSecret is required"},
		{"short JWT secret", []string{"secrets.jwtSecret=short"}, "at least 32 characters"},
		{"no database password", []string{"secrets.postgresPassword="}, "secrets.postgresPassword is required"},
		{"password not URL-safe", []string{"secrets.postgresPassword=a@b/c"}, "URL-safe"},
		{"external database without DSN", []string{"postgresql.enabled=false"}, "postgresql.externalDSN is required"},
		{"CI without its key", []string{"secrets.ciSecretsKey="}, "secrets.ciSecretsKey is required"},
		{"no external URL", []string{"externalURL="}, "externalURL is required"},
		{"external Redis without address", []string{"redis.enabled=false"}, "redis.externalAddr is required"},
		{"two ci-svc on a file bucket", []string{"ci.replicas=2"}, "needs an s3://"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, errText := render(t, tc.sets...)
			if !strings.Contains(errText, tc.want) {
				t.Errorf("render error %q, want it to contain %q", errText, tc.want)
			}
		})
	}
}

func TestExternalDatabaseAndExistingSecret(t *testing.T) {
	objs := mustRender(t, "postgresql.enabled=false", "postgresql.externalDSN=postgres://u:p@db.example:5432/git2")
	if find(objs, "StatefulSet", "t-postgres") != nil {
		t.Error("postgresql.enabled=false still renders the PostgreSQL StatefulSet")
	}
	if s := find(objs, "Secret", "t-secrets"); s == nil || s.StringData["postgres-dsn"] != "postgres://u:p@db.example:5432/git2" {
		t.Errorf("the Secret does not carry the external DSN: %+v", s)
	}

	objs = mustRender(t, "secrets.existingSecret=mine", "secrets.jwtSecret=", "secrets.postgresPassword=", "secrets.ciSecretsKey=")
	for _, o := range objs {
		if o.Kind == "Secret" {
			t.Errorf("existingSecret set, but the chart renders Secret %s", o.Metadata.Name)
		}
	}
}

func TestCIOff(t *testing.T) {
	objs := mustRender(t, "ci.enabled=false", "secrets.ciSecretsKey=")
	for _, o := range objs {
		if strings.Contains(o.Metadata.Name, "ci-") {
			t.Errorf("ci.enabled=false renders %s %s", o.Kind, o.Metadata.Name)
		}
	}
	sts := find(objs, "StatefulSet", "t-git-svc")
	for _, e := range sts.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "GIT2_GITSVC_EVENT_SINKS" && e.Value != "" {
			t.Errorf("git-svc sends events to %q with CI off", e.Value)
		}
	}
}
