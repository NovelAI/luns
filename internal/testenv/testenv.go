// Package testenv starts a real kube-apiserver and etcd through envtest and
// provides helpers for luns integration tests: kubeconfigs with several
// contexts, a fault-injecting TCP proxy, and a fake exec credential plugin.
package testenv

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// ReaderRole is a ClusterRole allowing get, list, and watch on every resource.
const ReaderRole = "luns-reader"

// Env is a running API server shared by the tests of one package.
type Env struct {
	env      *envtest.Environment
	Config   *rest.Config
	Kube     kubernetes.Interface
	Dir      string
	admin    *clientcmdapi.Config
	pluginMu sync.Mutex
	plugin   string
}

// assetsDir finds envtest binaries: $KUBEBUILDER_ASSETS, else setup-envtest.
func assetsDir() (string, error) {
	if d := os.Getenv("KUBEBUILDER_ASSETS"); d != "" {
		return d, nil
	}
	tool, err := exec.LookPath("setup-envtest")
	if err != nil {
		home, _ := os.UserHomeDir()
		tool = filepath.Join(home, "go", "bin", "setup-envtest")
		if _, err := os.Stat(tool); err != nil {
			return "", fmt.Errorf("envtest binaries not found: set KUBEBUILDER_ASSETS or install setup-envtest (go install sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25)")
		}
	}
	home, _ := os.UserHomeDir()
	out, err := exec.Command(tool, "use", "1.35.x", "-p", "path", "--bin-dir", filepath.Join(home, ".local", "share", "kubebuilder-envtest")).Output()
	if err != nil {
		return "", fmt.Errorf("setup-envtest: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// Start starts the API server. Call Stop when done, typically from TestMain.
func Start() (*Env, error) {
	assets, err := assetsDir()
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "luns-test-")
	if err != nil {
		return nil, err
	}
	env := &envtest.Environment{BinaryAssetsDirectory: assets}
	cfg, err := env.Start()
	if err != nil {
		return nil, err
	}
	user, err := env.AddUser(envtest.User{Name: "admin", Groups: []string{"system:masters"}}, nil)
	if err != nil {
		env.Stop()
		return nil, err
	}
	kcBytes, err := user.KubeConfig()
	if err != nil {
		env.Stop()
		return nil, err
	}
	admin, err := clientcmd.Load(kcBytes)
	if err != nil {
		env.Stop()
		return nil, err
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		env.Stop()
		return nil, err
	}
	// envtest runs no controller-manager, so aggregated roles such as "view" stay empty.
	reader := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: ReaderRole},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"get", "list", "watch"}}},
	}
	if _, err := kube.RbacV1().ClusterRoles().Create(context.Background(), reader, metav1.CreateOptions{}); err != nil {
		env.Stop()
		return nil, err
	}
	return &Env{env: env, Config: cfg, Kube: kube, Dir: dir, admin: admin}, nil
}

// Stop stops the API server and removes temporary files.
func (e *Env) Stop() {
	_ = e.env.Stop()
	_ = os.RemoveAll(e.Dir)
}

// ServerURL is the API server URL.
func (e *Env) ServerURL() string {
	for _, c := range e.admin.Clusters {
		return c.Server
	}
	return ""
}

// Kubeconfig builds kubeconfig files from context definitions.
type Kubeconfig struct {
	e   *Env
	cfg *clientcmdapi.Config
}

// NewKubeconfig starts an empty kubeconfig that reuses the envtest CA.
func (e *Env) NewKubeconfig() *Kubeconfig {
	return &Kubeconfig{e: e, cfg: clientcmdapi.NewConfig()}
}

func (e *Env) adminParts() (*clientcmdapi.Cluster, *clientcmdapi.AuthInfo) {
	var cl *clientcmdapi.Cluster
	for _, c := range e.admin.Clusters {
		cl = c
	}
	var ai *clientcmdapi.AuthInfo
	for _, a := range e.admin.AuthInfos {
		ai = a
	}
	return cl, ai
}

// Admin adds a context with system:masters client certificates. server overrides the URL when not empty.
func (k *Kubeconfig) Admin(name, server string) *Kubeconfig {
	cl, ai := k.e.adminParts()
	c := cl.DeepCopy()
	if server != "" {
		c.Server = server
	}
	k.cfg.Clusters[name] = c
	k.cfg.AuthInfos[name] = ai.DeepCopy()
	k.cfg.Contexts[name] = &clientcmdapi.Context{Cluster: name, AuthInfo: name}
	return k
}

// Exec adds a context authenticated by an exec plugin.
func (k *Kubeconfig) Exec(name, server, command string, args ...string) *Kubeconfig {
	cl, _ := k.e.adminParts()
	c := cl.DeepCopy()
	if server != "" {
		c.Server = server
	}
	k.cfg.Clusters[name] = c
	k.cfg.AuthInfos[name] = &clientcmdapi.AuthInfo{Exec: &clientcmdapi.ExecConfig{
		APIVersion: "client.authentication.k8s.io/v1", Command: command, Args: args,
		InteractiveMode: clientcmdapi.NeverExecInteractiveMode,
	}}
	k.cfg.Contexts[name] = &clientcmdapi.Context{Cluster: name, AuthInfo: name}
	return k
}

// Namespace sets the default namespace of an existing context.
func (k *Kubeconfig) Namespace(context, ns string) *Kubeconfig {
	k.cfg.Contexts[context].Namespace = ns
	return k
}

// Write writes the kubeconfig to a file in dir and returns its path.
func (k *Kubeconfig) Write(t testing.TB, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "kubeconfig")
	if err := clientcmd.WriteToFile(*k.cfg, p); err != nil {
		t.Fatal(err)
	}
	return p
}

// Namespace creates a namespace with a unique name and deletes it at cleanup.
func (e *Env) Namespace(t testing.TB, prefix string) string {
	t.Helper()
	ns, err := e.Kube.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: prefix + "-"}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = e.Kube.CoreV1().Namespaces().Delete(context.Background(), ns.Name, metav1.DeleteOptions{})
	})
	return ns.Name
}

// ServiceAccountToken creates a service account in ns bound to the given
// cluster role (or roles in the given namespaces when roleNamespaces is set),
// and returns a bearer token for it.
func (e *Env) ServiceAccountToken(t testing.TB, ns, name, clusterRole string, roleNamespaces ...string) string {
	t.Helper()
	ctx := context.Background()
	if _, err := e.Kube.CoreV1().ServiceAccounts(ns).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	subject := []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: ns}}
	ref := rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: clusterRole}
	if len(roleNamespaces) == 0 {
		crb := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: ns + "-" + name}, Subjects: subject, RoleRef: ref}
		if _, err := e.Kube.RbacV1().ClusterRoleBindings().Create(ctx, crb, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = e.Kube.RbacV1().ClusterRoleBindings().Delete(context.Background(), crb.Name, metav1.DeleteOptions{})
		})
	} else {
		for _, rn := range roleNamespaces {
			rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: rn}, Subjects: subject, RoleRef: ref}
			if _, err := e.Kube.RbacV1().RoleBindings(rn).Create(ctx, rb, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	tr, err := e.Kube.CoreV1().ServiceAccounts(ns).CreateToken(ctx, name, &authnv1.TokenRequest{Spec: authnv1.TokenRequestSpec{ExpirationSeconds: ptr(int64(3600))}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return tr.Status.Token
}

func ptr[T any](v T) *T { return &v }

// Plugin returns the path of the fake exec credential plugin, building it once.
func (e *Env) Plugin(t testing.TB) string {
	t.Helper()
	e.pluginMu.Lock()
	defer e.pluginMu.Unlock()
	if e.plugin != "" {
		return e.plugin
	}
	_, file, _, _ := runtime.Caller(0)
	src := filepath.Join(filepath.Dir(file), "fakeplugin")
	out := filepath.Join(e.Dir, "fakeplugin")
	cmd := exec.Command("go", "build", "-o", out, ".")
	cmd.Dir = src
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building fake plugin: %v\n%s", err, b)
	}
	e.plugin = out
	return out
}

// Proxy is a TCP proxy in front of the API server that can drop connections.
type Proxy struct {
	ln     net.Listener
	target string

	mu    sync.Mutex
	conns map[net.Conn]struct{}
	down  bool
}

// NewProxy starts a proxy to the API server and stops it at cleanup.
func (e *Env) NewProxy(t testing.TB) *Proxy {
	t.Helper()
	u, err := url.Parse(e.ServerURL())
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &Proxy{ln: ln, target: u.Host, conns: map[net.Conn]struct{}{}}
	go p.serve()
	t.Cleanup(func() { ln.Close(); p.Cut() })
	return p
}

// URL is the proxy's https URL.
func (p *Proxy) URL() string { return "https://" + p.ln.Addr().String() }

func (p *Proxy) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		down := p.down
		p.mu.Unlock()
		if down {
			c.Close()
			continue
		}
		go p.handle(c)
	}
}

func (p *Proxy) handle(c net.Conn) {
	up, err := net.DialTimeout("tcp", p.target, 5*time.Second)
	if err != nil {
		c.Close()
		return
	}
	p.mu.Lock()
	p.conns[c] = struct{}{}
	p.conns[up] = struct{}{}
	p.mu.Unlock()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, c); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, up); done <- struct{}{} }()
	<-done
	c.Close()
	up.Close()
	p.mu.Lock()
	delete(p.conns, c)
	delete(p.conns, up)
	p.mu.Unlock()
}

// Cut closes every open connection.
func (p *Proxy) Cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.conns {
		c.Close()
	}
}

// SetDown refuses new connections while down is true, and cuts open ones when going down.
func (p *Proxy) SetDown(down bool) {
	p.mu.Lock()
	p.down = down
	p.mu.Unlock()
	if down {
		p.Cut()
	}
}
