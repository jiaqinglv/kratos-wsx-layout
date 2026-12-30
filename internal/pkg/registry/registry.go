// Package registry 提供服务发现实现：静态节点与 DNS（适用于 K8s Headless Service）。
package registry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	kratosregistry "github.com/go-kratos/kratos/v3/registry"
)

const (
	defaultDNSPort     = 9000
	defaultDNSInterval = 5 * time.Second
)

// Options 配置服务发现。
type Options struct {
	Kind            string
	Nodes           []string
	DNSName         string
	DNSPort         int
	RefreshInterval time.Duration
	Insecure        bool
	Version         string
}

// New 根据配置创建 Discovery；direct 模式返回 nil（使用直连地址）。
func New(opts Options) (kratosregistry.Discovery, error) {
	switch opts.Kind {
	case "", "direct":
		return nil, nil
	case "static":
		if len(opts.Nodes) == 0 {
			return nil, errors.New("registry: static nodes are empty")
		}
		return NewStatic(opts.Nodes, opts.Insecure, opts.Version), nil
	case "dns":
		if strings.TrimSpace(opts.DNSName) == "" {
			return nil, errors.New("registry: dns_name is required")
		}
		port := opts.DNSPort
		if port < 0 || port > 65535 {
			return nil, fmt.Errorf("registry: invalid dns_port %d", port)
		}
		if port == 0 {
			port = defaultDNSPort
		}
		interval := opts.RefreshInterval
		if interval <= 0 {
			interval = 30 * time.Second
		}
		return NewDNS(opts.DNSName, port, interval, opts.Insecure, opts.Version), nil
	default:
		return nil, fmt.Errorf("registry: unsupported kind %q", opts.Kind)
	}
}

func normalizeNode(node string) string {
	node = strings.TrimSpace(node)
	return strings.TrimPrefix(strings.TrimPrefix(node, "grpc://"), "grpcs://")
}

func buildEndpoint(node string, insecure bool) string {
	scheme := "grpc"
	if !insecure {
		scheme = "grpcs"
	}
	return scheme + "://" + normalizeNode(node)
}

func newInstances(serviceName string, nodes []string, insecure bool, version string) []*kratosregistry.ServiceInstance {
	instances := make([]*kratosregistry.ServiceInstance, 0, len(nodes))
	seen := make(map[string]struct{}, len(nodes))
	for _, raw := range nodes {
		node := normalizeNode(raw)
		if node == "" {
			continue
		}
		if _, ok := seen[node]; ok {
			continue
		}
		seen[node] = struct{}{}
		instances = append(instances, &kratosregistry.ServiceInstance{
			ID:        fmt.Sprintf("%s-%s", serviceName, node),
			Name:      serviceName,
			Version:   version,
			Endpoints: []string{buildEndpoint(node, insecure)},
		})
	}
	return instances
}

// Static 是静态节点发现。
type Static struct {
	nodes    []string
	insecure bool
	version  string
}

// NewStatic 创建静态节点发现。
func NewStatic(nodes []string, insecure bool, version string) *Static {
	return &Static{nodes: append([]string(nil), nodes...), insecure: insecure, version: version}
}

// GetService 实现 registry.Discovery。
func (s *Static) GetService(_ context.Context, serviceName string) ([]*kratosregistry.ServiceInstance, error) {
	return newInstances(serviceName, s.nodes, s.insecure, s.version), nil
}

// Watch 实现 registry.Discovery。
func (s *Static) Watch(ctx context.Context, serviceName string) (kratosregistry.Watcher, error) {
	instances := newInstances(serviceName, s.nodes, s.insecure, s.version)
	return &staticWatcher{instances: instances, ctx: ctx, stop: make(chan struct{})}, nil
}

type staticWatcher struct {
	instances []*kratosregistry.ServiceInstance
	ctx       context.Context
	once      sync.Once
	sent      atomic.Bool
	stop      chan struct{}
}

// Next 首次返回静态实例，之后阻塞直到 Stop 或上下文取消。
func (w *staticWatcher) Next() ([]*kratosregistry.ServiceInstance, error) {
	select {
	case <-w.stop:
		return nil, context.Canceled
	default:
	}
	if w.sent.CompareAndSwap(false, true) {
		return w.instances, nil
	}
	select {
	case <-w.stop:
		return nil, context.Canceled
	case <-w.ctx.Done():
		return nil, w.ctx.Err()
	}
}

// Stop 停止静态 watcher 并解除 Next 阻塞。
func (w *staticWatcher) Stop() error {
	w.once.Do(func() { close(w.stop) })
	return nil
}

// DNS 通过解析 A/AAAA 记录发现节点。
type DNS struct {
	name     string
	port     int
	interval time.Duration
	insecure bool
	version  string
	resolver *net.Resolver
}

var dnsLookupHost = func(ctx context.Context, resolver *net.Resolver, name string) ([]string, error) {
	return resolver.LookupHost(ctx, name)
}

// NewDNS 创建 DNS 发现。interval<=0 时使用默认值 5s。
func NewDNS(name string, port int, interval time.Duration, insecure bool, version string) *DNS {
	if interval <= 0 {
		interval = defaultDNSInterval
	}
	return &DNS{
		name:     strings.TrimSpace(name),
		port:     port,
		interval: interval,
		insecure: insecure,
		version:  version,
		resolver: net.DefaultResolver,
	}
}

func (d *DNS) validate() error {
	if d.name == "" {
		return errors.New("registry: dns name is required")
	}
	if d.port <= 0 || d.port > 65535 {
		return fmt.Errorf("registry: invalid dns port %d", d.port)
	}
	return nil
}

// GetService 实现 registry.Discovery。
func (d *DNS) GetService(ctx context.Context, serviceName string) ([]*kratosregistry.ServiceInstance, error) {
	nodes, err := d.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return newInstances(serviceName, nodes, d.insecure, d.version), nil
}

// Watch 实现 registry.Discovery。
func (d *DNS) Watch(ctx context.Context, serviceName string) (kratosregistry.Watcher, error) {
	if err := d.validate(); err != nil {
		return nil, err
	}
	watchCtx, cancel := context.WithCancel(ctx)
	w := &dnsWatcher{
		dns:      d,
		service:  serviceName,
		updates:  make(chan []*kratosregistry.ServiceInstance, 1),
		done:     make(chan struct{}),
		stopOnce: sync.Once{},
		cancel:   cancel,
		exit:     make(chan struct{}),
	}
	go w.run(watchCtx)
	return w, nil
}

func (d *DNS) resolve(ctx context.Context) ([]string, error) {
	if err := d.validate(); err != nil {
		return nil, err
	}
	hosts, err := dnsLookupHost(ctx, d.resolver, d.name)
	if err != nil {
		return nil, fmt.Errorf("registry: lookup %q: %w", d.name, err)
	}
	nodes := make([]string, 0, len(hosts))
	for _, raw := range hosts {
		host := strings.TrimSpace(raw)
		if host == "" {
			continue
		}
		nodes = append(nodes, net.JoinHostPort(host, strconv.Itoa(d.port)))
	}
	sort.Strings(nodes)
	unique := nodes[:0]
	for _, node := range nodes {
		if len(unique) == 0 || unique[len(unique)-1] != node {
			unique = append(unique, node)
		}
	}
	return unique, nil
}

type dnsWatcher struct {
	dns      *DNS
	service  string
	updates  chan []*kratosregistry.ServiceInstance
	done     chan struct{}
	stopOnce sync.Once
	cancel   context.CancelFunc
	exit     chan struct{}
}

func (w *dnsWatcher) run(ctx context.Context) {
	defer func() {
		w.stop()
		if w.exit != nil {
			close(w.exit)
		}
	}()
	var (
		last string
		sent bool
	)
	ticker := time.NewTicker(w.dns.interval)
	defer ticker.Stop()
	for {
		nodes, err := w.dns.resolve(ctx)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("registry: dns lookup failed",
					slog.String("service", w.service),
					slog.String("name", w.dns.name),
					slog.Any("error", err),
				)
			}
		} else {
			instances := newInstances(w.service, nodes, w.dns.insecure, w.dns.version)
			key := instancesKey(instances)
			if !sent || key != last {
				last = key
				sent = true
				select {
				case w.updates <- instances:
				case <-ctx.Done():
					return
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func instancesKey(instances []*kratosregistry.ServiceInstance) string {
	parts := make([]string, 0, len(instances))
	for _, ins := range instances {
		parts = append(parts, ins.ID+":"+strings.Join(ins.Endpoints, ","))
	}
	return strings.Join(parts, "|")
}

// Next 返回 DNS 解析结果更新。
func (w *dnsWatcher) Next() ([]*kratosregistry.ServiceInstance, error) {
	select {
	case <-w.done:
		return nil, context.Canceled
	default:
	}
	select {
	case instances := <-w.updates:
		return instances, nil
	case <-w.done:
		return nil, context.Canceled
	}
}

// Stop 停止 DNS watcher、取消在途解析、解除 Next 阻塞并等待后台协程退出。
func (w *dnsWatcher) Stop() error {
	w.stop()
	if w.exit != nil {
		<-w.exit
	}
	return nil
}

func (w *dnsWatcher) stop() {
	w.stopOnce.Do(func() {
		if w.cancel != nil {
			w.cancel()
		}
		close(w.done)
	})
}
