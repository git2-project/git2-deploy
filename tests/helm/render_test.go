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
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/git2-project/git2-deploy/internal/git2ctl"
	"go.yaml.in/yaml/v3"
)

// object is the part of a rendered manifest the checks read.
type object struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		Replicas *int `yaml:"replicas"`
		Strategy struct {
			Type          string `yaml:"type"`
			RollingUpdate struct {
				MaxSurge any `yaml:"maxSurge"`
			} `yaml:"rollingUpdate"`
		} `yaml:"strategy"`
		Type                  string  `yaml:"type"`
		ExternalTrafficPolicy string  `yaml:"externalTrafficPolicy"`
		Template              podTmpl `yaml:"template"`
		Rules                 []struct {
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
	Metadata struct {
		Labels      map[string]string `yaml:"labels"`
		Annotations map[string]string `yaml:"annotations"`
	} `yaml:"metadata"`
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
	Args  []string `yaml:"args"`
	Image string   `yaml:"image"`
}

func (c container) env(name string) (string, bool) {
	for _, e := range c.Env {
		if e.Name == name {
			return e.Value, true
		}
	}
	return "", false
}

// base are the values every check starts from; each test adds its own.
var base = []string{
	"externalURL=http://127.0.0.1:8080",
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
	return renderAs(t, "t", sets...)
}

// renderAs is render with another release name. Without helm the checks
// fail, not skip: a suite where nothing ran must not print ok. Set
// GIT2_SKIP_HELM=1 to skip them on purpose.
func renderAs(t *testing.T, release string, sets ...string) ([]object, string) {
	t.Helper()
	return renderDir(t, chartDir(t), release, sets...)
}

// renderDir renders the chart in dir (a copy, for tests that change Chart.yaml).
func renderDir(t *testing.T, dir, release string, sets ...string) ([]object, string) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		if os.Getenv("GIT2_SKIP_HELM") == "1" {
			t.Skip("GIT2_SKIP_HELM=1: chart checks skipped")
		}
		t.Fatal("helm is not installed; the chart checks need it (brew install helm), or set GIT2_SKIP_HELM=1")
	}
	args := []string{"template", release, dir, "--skip-tests"}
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

// Default: the gateway's own LoadBalancer Service keeps client addresses
// (externalTrafficPolicy Local); every other Service is ClusterIP and there
// is no Ingress.
func TestGatewayIsTheOnlyEntry(t *testing.T) {
	objs := mustRender(t)
	for _, o := range objs {
		switch {
		case o.Kind == "Ingress":
			t.Errorf("expose=loadBalancer renders Ingress %s", o.Metadata.Name)
		case o.Kind == "Service" && o.Metadata.Name == "t-gateway":
			if o.Spec.Type != "LoadBalancer" || o.Spec.ExternalTrafficPolicy != "Local" {
				t.Errorf("gateway Service is %s/%s, want LoadBalancer/Local", o.Spec.Type, o.Spec.ExternalTrafficPolicy)
			}
		case o.Kind == "Service" && o.Spec.Type != "" && o.Spec.Type != "ClusterIP":
			t.Errorf("Service %s is %s by default, want ClusterIP", o.Metadata.Name, o.Spec.Type)
		}
	}
}

func TestIngressModeRoutesOnlyToTheGateway(t *testing.T) {
	objs := mustRender(t, "expose=ingress")
	var ingresses []object
	for _, o := range objs {
		if o.Kind == "Ingress" {
			ingresses = append(ingresses, o)
		}
		if o.Kind == "Service" && o.Spec.Type != "" && o.Spec.Type != "ClusterIP" {
			t.Errorf("expose=ingress: Service %s is %s, want ClusterIP", o.Metadata.Name, o.Spec.Type)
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

// With a TLS Secret the gateway terminates TLS itself, which gives HSTS and
// the HTTP redirect (compose.tls.yaml does the same).
func TestGatewayTerminatesTLS(t *testing.T) {
	objs := mustRender(t, "externalURL=https://git.example.com", "gateway.tls.secretName=git2-tls")
	gw := find(objs, "Deployment", "t-gateway").Spec.Template.Spec.Containers[0]
	for name, want := range map[string]string{
		"GATEWAY_TLS_CERT_FILE":      "/etc/git2/tls/tls.crt",
		"GATEWAY_HTTP_REDIRECT_PORT": "8080",
		"GIT2_EXTERNAL_URL":          "https://git.example.com",
	} {
		if got, _ := gw.env(name); got != want {
			t.Errorf("gateway %s = %q, want %q", name, got, want)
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

// git2 core and git-svc's Smart HTTP (which trusts X-Git2-User-Id) accept
// only the gateway. Each policy must select its own pods, and no rule may
// leave out ports or from (either would open the port to everyone).
func TestOnlyTheGatewayReachesTrustingPorts(t *testing.T) {
	objs := mustRender(t)
	for _, tc := range []struct {
		target string
		port   int
	}{{"git2", 8080}, {"git-svc", 9080}} {
		np := find(objs, "NetworkPolicy", "t-"+tc.target)
		if np == nil {
			t.Fatalf("no NetworkPolicy for %s", tc.target)
		}
		if got := np.Spec.PodSelector.MatchLabels["app.kubernetes.io/component"]; got != tc.target {
			t.Errorf("the %s policy selects component %q", tc.target, got)
		}
		found := false
		for _, rule := range np.Spec.Ingress {
			if len(rule.Ports) == 0 || len(rule.From) == 0 {
				t.Errorf("%s: a rule without ports or from opens everything: %+v", tc.target, rule)
			}
			if len(rule.Ports) != 1 || rule.Ports[0].Port != tc.port {
				continue
			}
			found = true
			if len(rule.From) != 1 || rule.From[0].PodSelector == nil ||
				rule.From[0].PodSelector.MatchLabels["app.kubernetes.io/component"] != "gateway" {
				t.Errorf("%s:%d is open to %+v, want the gateway only", tc.target, tc.port, rule.From)
			}
		}
		if !found {
			t.Errorf("no rule for %s:%d", tc.target, tc.port)
		}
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
		{"public plain HTTP", []string{"externalURL=http://git.example.com"}, "must be https://"},
		{"TLS at the gateway without a certificate", []string{"externalURL=https://git.example.com"}, "gateway.tls.secretName is required"},
		{"TLS at the Ingress without a certificate", []string{"externalURL=https://git.example.com", "expose=ingress"}, "ingress.tlsSecret is required"},
		{"unknown expose", []string{"expose=nodePort"}, "expose must be"},
		{"runner port exposed without TLS", []string{"ci.runner.service.type=LoadBalancer"}, "ci.runner.tlsSecret is required"},
		// An empty from: in a NetworkPolicy rule admits every source.
		{"runner port open to everyone", []string{"ci.runner.cidrs=null"}, "ci.runner.cidrs must name"},
		{"runner CIDRs only empty strings", []string{"ci.runner.cidrs={}"}, "ci.runner.cidrs must name"},
		{"pools larger than max_connections", []string{"git2.replicas=20"}, "database connections"},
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

func TestLongReleaseNameIsRefused(t *testing.T) {
	_, errText := renderAs(t, strings.Repeat("a", 31))
	if !strings.Contains(errText, "at most 30 characters") {
		t.Errorf("a 31-character release name rendered: %q", errText)
	}
}

// A changed Secret must restart the pods that read it together, and a chart
// version bump must not restart any pod.
func TestPodTemplates(t *testing.T) {
	objs := mustRender(t)
	for _, name := range []string{"t-git2", "t-gateway"} {
		if find(objs, "Deployment", name).Spec.Template.Metadata.Annotations["checksum/secret"] == "" {
			t.Errorf("%s has no checksum/secret annotation", name)
		}
	}
	rotated, errText := render(t, "secrets.jwtSecret="+strings.Repeat("r", 64))
	if errText != "" {
		t.Fatal(errText)
	}
	sum := func(objs []object) string {
		return find(objs, "Deployment", "t-git2").Spec.Template.Metadata.Annotations["checksum/secret"]
	}
	if sum(objs) == sum(rotated) {
		t.Error("checksum/secret does not change with jwtSecret, so a rotation would not reach the pods")
	}
	for _, w := range workloads(objs) {
		if _, ok := w.Spec.Template.Metadata.Labels["helm.sh/chart"]; ok {
			t.Errorf("%s: the pod template carries helm.sh/chart, so a chart bump restarts it", w.Metadata.Name)
		}
	}
}

// A chart version bump alone must not change any pod template: git-svc has
// one replica, so a restart is a push and clone outage. The recheck found
// the Secret checksum hashing the Secret's helm.sh/chart label.
func TestChartBumpRestartsNothing(t *testing.T) {
	src := chartDir(t)
	dst := filepath.Join(t.TempDir(), "git2")
	if err := os.CopyFS(dst, os.DirFS(src)); err != nil {
		t.Fatal(err)
	}
	meta, err := os.ReadFile(filepath.Join(dst, "Chart.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	bumped := strings.Replace(string(meta), "\nversion: ", "\nversion: 9", 1)
	if bumped == string(meta) {
		t.Fatal("Chart.yaml has no version line to bump")
	}
	if err := os.WriteFile(filepath.Join(dst, "Chart.yaml"), []byte(bumped), 0o644); err != nil {
		t.Fatal(err)
	}
	before := mustRender(t)
	after, errText := renderDir(t, dst, "t")
	if errText != "" {
		t.Fatalf("render of the bumped chart: %s", errText)
	}
	for _, w := range workloads(before) {
		a := find(after, w.Kind, w.Metadata.Name)
		if !maps.Equal(w.Spec.Template.Metadata.Annotations, a.Spec.Template.Metadata.Annotations) ||
			!maps.Equal(w.Spec.Template.Metadata.Labels, a.Spec.Template.Metadata.Labels) {
			t.Errorf("%s %s: a chart version bump changes the pod template, so it restarts", w.Kind, w.Metadata.Name)
		}
	}
}

// The connection budget in validate.yaml counts one extra pod per Deployment
// during a rollout, so every rolling Deployment must surge by exactly one
// (the default, 25%, adds more at higher replica counts).
func TestRolloutsSurgeByOne(t *testing.T) {
	objs, errText := render(t, "ci.bucketURL=s3://bucket/git2", "ci.replicas=3")
	if errText != "" {
		t.Fatal(errText)
	}
	for _, name := range []string{"t-git2", "t-gateway", "t-ci-svc"} {
		st := find(objs, "Deployment", name).Spec.Strategy
		if st.Type != "RollingUpdate" || st.RollingUpdate.MaxSurge != 1 {
			t.Errorf("%s: strategy %q with maxSurge %v, want RollingUpdate with maxSurge 1", name, st.Type, st.RollingUpdate.MaxSurge)
		}
	}
}

// The wait must fail when the image holds no migrations, or an empty list
// would let every service through.
func TestWaitForMigrationsFailsClosed(t *testing.T) {
	gs := find(mustRender(t), "StatefulSet", "t-git-svc").Spec.Template.Spec.InitContainers[0]
	script := strings.Join(gs.Args, "\n")
	for _, want := range []string{`[ -n "$want" ] || {`, "exit 1", "WAIT_SECONDS"} {
		if !strings.Contains(script, want) {
			t.Errorf("wait-for-migrations lacks %q", want)
		}
	}
	if _, ok := gs.env("PGPASSWORD"); !ok {
		t.Error("wait-for-migrations puts the password in the DSN, so it shows in the process arguments")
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

// git2 core finds ci-svc for Dash's pipeline pages (git2#83) through
// CI_SVC_GRPC_ADDR; without it they answer that pipelines are unavailable.
func TestGit2CoreFindsCISvc(t *testing.T) {
	git2 := func(objs []object) container {
		d := find(objs, "Deployment", "t-git2")
		if d == nil {
			t.Fatal("no Deployment t-git2")
		}
		return d.Spec.Template.Spec.Containers[0]
	}
	if got, _ := git2(mustRender(t)).env("CI_SVC_GRPC_ADDR"); got != "t-ci-svc:9090" {
		t.Errorf("git2 core CI_SVC_GRPC_ADDR = %q, want t-ci-svc:9090", got)
	}
	if got, ok := git2(mustRender(t, "ci.enabled=false", "secrets.ciSecretsKey=")).env("CI_SVC_GRPC_ADDR"); ok {
		t.Errorf("CI off, git2 core has CI_SVC_GRPC_ADDR=%q, want none", got)
	}
}

// The chart runs the ci-svc git2ctl and Compose pin; the pin moves by hand
// (ADR 0005), so a bump that misses values.yaml fails here.
func TestCISvcImageIsGit2ctlsDefault(t *testing.T) {
	d := find(mustRender(t), "Deployment", "t-ci-svc")
	if d == nil {
		t.Fatal("no Deployment t-ci-svc")
	}
	if got := d.Spec.Template.Spec.Containers[0].Image; got != git2ctl.DefaultCISvcImage {
		t.Errorf("ci-svc image %q, want git2ctl's %s", got, git2ctl.DefaultCISvcImage)
	}
}

func TestCIOff(t *testing.T) {
	objs := mustRender(t, "ci.enabled=false", "secrets.ciSecretsKey=")
	// No runner port, so no runner CIDRs to check.
	mustRender(t, "ci.enabled=false", "secrets.ciSecretsKey=", "ci.runner.cidrs=null")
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
