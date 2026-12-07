package core

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
	"k8s.io/streaming/pkg/httpstream"

	"github.com/NovelAI/luns/core/api"
)

// portForward forwards a local port to a pod, or to a ready pod behind a
// service. When the pod goes away, it resolves a new pod and reconnects on the
// same local port.
type portForward struct {
	c      *Core
	cl     *cluster
	ctx    context.Context
	cancel context.CancelFunc

	mu     sync.Mutex
	status api.PortForwardStatus
}

// StartPortForward starts a port-forward. It lasts until StopPortForward or Close.
func (c *Core) StartPortForward(spec api.PortForwardSpec) (api.PortForwardID, error) {
	cl, ref, _, err := c.resolveRef(c.ctx, spec.Target)
	if err != nil {
		return "", err
	}
	if ref.GVR.Resource != "pods" && ref.GVR.Resource != "services" {
		return "", &api.Error{Kind: api.ErrInvalid, Message: "port-forward needs a pod or a service"}
	}
	spec.Target = ref
	if spec.Address == "" {
		spec.Address = "127.0.0.1"
	}
	localPort := spec.LocalPort
	if localPort == 0 {
		ln, err := net.Listen("tcp", net.JoinHostPort(spec.Address, "0"))
		if err != nil {
			return "", err
		}
		localPort = ln.Addr().(*net.TCPAddr).Port
		ln.Close()
	}
	ctx, cancel := context.WithCancel(cl.ctx)
	pf := &portForward{c: c, cl: cl, ctx: ctx, cancel: cancel}
	pf.status = api.PortForwardStatus{ID: api.PortForwardID(c.newID("pf")), Spec: spec, State: api.PFStarting, LocalPort: localPort}
	c.mu.Lock()
	c.pfs[pf.status.ID] = pf
	c.mu.Unlock()
	pf.emit()
	go pf.run()
	return pf.status.ID, nil
}

// StopPortForward stops a port-forward and removes it from the list.
func (c *Core) StopPortForward(id api.PortForwardID) {
	c.mu.Lock()
	pf := c.pfs[id]
	delete(c.pfs, id)
	c.mu.Unlock()
	if pf != nil {
		pf.close()
	}
}

// PortForwards lists active port-forwards.
func (c *Core) PortForwards() []api.PortForwardStatus {
	c.mu.Lock()
	pfs := make([]*portForward, 0, len(c.pfs))
	for _, pf := range c.pfs {
		pfs = append(pfs, pf)
	}
	c.mu.Unlock()
	out := make([]api.PortForwardStatus, 0, len(pfs))
	for _, pf := range pfs {
		pf.mu.Lock()
		out = append(out, pf.status)
		pf.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (pf *portForward) close() {
	pf.cancel()
	pf.set(api.PFStopped, "", nil)
}

func (pf *portForward) set(state api.PortForwardState, pod string, err *api.Error) {
	pf.mu.Lock()
	pf.status.State = state
	if pod != "" {
		pf.status.Pod = pod
	}
	pf.status.Error = err
	pf.mu.Unlock()
	pf.emit()
}

func (pf *portForward) emit() {
	pf.mu.Lock()
	st := pf.status
	pf.mu.Unlock()
	pf.c.publish(api.Event{Type: api.EvPortForward, PortForward: &st})
}

func (pf *portForward) run() {
	for attempt := 0; pf.ctx.Err() == nil; attempt++ {
		pod, port, err := pf.resolve()
		if err == nil {
			err = pf.forward(pod, port)
			if err == nil {
				attempt = 0
			}
		}
		if pf.ctx.Err() != nil {
			return
		}
		ae := classify(err)
		if err == nil {
			ae = &api.Error{Kind: api.ErrUnreachable, Message: "connection to pod lost"}
		}
		pf.set(api.PFReconnecting, "", ae)
		if !sleepCtx(pf.ctx, pf.cl.backoff(attempt)) {
			return
		}
	}
}

// resolve returns the pod and container port to forward to.
func (pf *portForward) resolve() (string, int, error) {
	spec := pf.status.Spec
	_, kube, err := pf.cl.clients()
	if err != nil {
		return "", 0, err
	}
	ctx, cancel := context.WithTimeout(pf.ctx, 15*time.Second)
	defer cancel()
	t := spec.Target
	if t.GVR.Resource == "pods" {
		p, err := kube.CoreV1().Pods(t.Namespace).Get(ctx, t.Name, metav1.GetOptions{})
		if err != nil {
			return "", 0, err
		}
		if p.Status.Phase != corev1.PodRunning {
			return "", 0, &api.Error{Kind: api.ErrUnreachable, Message: fmt.Sprintf("pod %s is %s", p.Name, p.Status.Phase)}
		}
		return p.Name, spec.RemotePort, nil
	}
	svc, err := kube.CoreV1().Services(t.Namespace).Get(ctx, t.Name, metav1.GetOptions{})
	if err != nil {
		return "", 0, err
	}
	var target *corev1.ServicePort
	for i, p := range svc.Spec.Ports {
		if int(p.Port) == spec.RemotePort {
			target = &svc.Spec.Ports[i]
		}
	}
	if target == nil {
		return "", 0, &api.Error{Kind: api.ErrInvalid, Message: fmt.Sprintf("service %s has no port %d", svc.Name, spec.RemotePort)}
	}
	slices, err := kube.DiscoveryV1().EndpointSlices(t.Namespace).List(ctx, metav1.ListOptions{LabelSelector: discoveryv1.LabelServiceName + "=" + svc.Name})
	if err != nil {
		return "", 0, err
	}
	for _, sl := range slices.Items {
		port := 0
		for _, p := range sl.Ports {
			if p.Port != nil && p.Name != nil && *p.Name == target.Name {
				port = int(*p.Port)
			}
		}
		for _, ep := range sl.Endpoints {
			if ep.TargetRef == nil || ep.TargetRef.Kind != "Pod" || (ep.Conditions.Ready != nil && !*ep.Conditions.Ready) {
				continue
			}
			if port == 0 {
				port = targetPortNumber(ctx, pf, t.Namespace, ep.TargetRef.Name, target.TargetPort)
			}
			if port != 0 {
				return ep.TargetRef.Name, port, nil
			}
		}
	}
	return "", 0, &api.Error{Kind: api.ErrUnreachable, Message: fmt.Sprintf("service %s has no ready pods", svc.Name)}
}

func targetPortNumber(ctx context.Context, pf *portForward, ns, pod string, tp intstr.IntOrString) int {
	if tp.Type == intstr.Int {
		return tp.IntValue()
	}
	_, kube, _ := pf.cl.clients()
	p, err := kube.CoreV1().Pods(ns).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		return 0
	}
	for _, c := range p.Spec.Containers {
		for _, cp := range c.Ports {
			if cp.Name == tp.StrVal {
				return int(cp.ContainerPort)
			}
		}
	}
	return 0
}

// forward runs one port-forward session to a pod until it fails or the pod goes away.
func (pf *portForward) forward(pod string, port int) error {
	spec := pf.status.Spec
	pf.cl.mu.Lock()
	cfg, host := rest.CopyConfig(pf.cl.restCfg), pf.cl.host
	pf.cl.mu.Unlock()
	u, err := url.Parse(host + objectPath(api.GVR{Version: "v1", Resource: "pods"}, spec.Target.Namespace, pod) + "/portforward")
	if err != nil {
		return err
	}
	tr, upgrader, err := spdy.RoundTripperFor(cfg)
	if err != nil {
		return err
	}
	spdyDialer := spdy.NewDialer(upgrader, &http.Client{Transport: tr}, http.MethodPost, u)
	tunnel, err := portforward.NewSPDYOverWebsocketDialer(u, cfg)
	if err != nil {
		return err
	}
	dialer := portforward.NewFallbackDialer(tunnel, spdyDialer, func(err error) bool {
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})
	stop := make(chan struct{})
	ready := make(chan struct{})
	fw, err := portforward.NewOnAddresses(dialer, []string{spec.Address}, []string{strconv.Itoa(pf.status.LocalPort) + ":" + strconv.Itoa(port)}, stop, ready, io.Discard, io.Discard)
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- fw.ForwardPorts() }()
	select {
	case <-ready:
		pf.set(api.PFActive, pod, nil)
	case err := <-done:
		return err
	case <-pf.ctx.Done():
		close(stop)
		<-done
		return nil
	}
	// The forwarder does not always notice a deleted pod. Check the pod as well.
	_, kube, _ := pf.cl.clients()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-pf.ctx.Done():
			close(stop)
			<-done
			return nil
		case <-tick.C:
			ctx, cancel := context.WithTimeout(pf.ctx, 5*time.Second)
			p, err := kube.CoreV1().Pods(spec.Target.Namespace).Get(ctx, pod, metav1.GetOptions{})
			cancel()
			gone := err != nil && httpCode(err) == http.StatusNotFound
			if err == nil && (p.DeletionTimestamp != nil || p.Status.Phase != corev1.PodRunning) {
				gone = true
			}
			if gone {
				close(stop)
				<-done
				return &api.Error{Kind: api.ErrUnreachable, Message: fmt.Sprintf("pod %s went away", pod)}
			}
		}
	}
}
