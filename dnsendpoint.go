package gateway

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/miekg/dns"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	externaldnsv1 "sigs.k8s.io/external-dns/apis/v1alpha1"
)

const (
	externalDNSHostnameIndex = "externalDNSHostname"
)

var externaldnsCRDClient rest.Interface

func newExternalDNSRESTClient(config *rest.Config) (rest.Interface, error) {
	scheme := runtime.NewScheme()
	if err := externaldnsv1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	gv := schema.GroupVersion{Group: "externaldns.k8s.io", Version: "v1alpha1"}
	cfgCopy := *config
	cfgCopy.GroupVersion = &gv
	cfgCopy.APIPath = "/apis"
	cfgCopy.NegotiatedSerializer = serializer.WithoutConversionCodecFactory{
		CodecFactory: serializer.NewCodecFactory(scheme),
	}
	return rest.RESTClientFor(&cfgCopy)
}

func initializeDNSEndpointController(ctx context.Context, ctrl *KubeController, gw *Gateway) {
	if !crdExists(apiextensionsClient, "dnsendpoints.externaldns.k8s.io") {
		return
	}
	if !slices.Contains(dereferenceStrings(gw.ConfiguredResources), "DNSEndpoint") {
		return
	}
	resource := gw.lookupResource("DNSEndpoint")
	if resource == nil {
		return
	}

	dnsEndpointController := cache.NewSharedIndexInformer(
		&cache.ListWatch{
			WatchFuncWithContext: dnsEndpointWatcher(""),
			ListWithContextFunc:  dnsEndpointLister(""),
		},
		&externaldnsv1.DNSEndpoint{},
		defaultResyncPeriod,
		cache.Indexers{externalDNSHostnameIndex: dnsEndpointTargetIndexFunc},
	)
	resource.lookup = noop
	resource.lookupRecords = lookupDNSEndpointRecords(dnsEndpointController)
	ctrl.controllers = append(ctrl.controllers, dnsEndpointController)
	log.Infof("DNSEndpoint controller initialized")
}

func dnsEndpointWatcher(ns string) func(context.Context, metav1.ListOptions) (watch.Interface, error) {
	return func(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
		opts.Watch = true
		return externaldnsCRDClient.Get().
			Resource("dnsendpoints").
			Namespace(ns).
			VersionedParams(&opts, metav1.ParameterCodec).
			Watch(ctx)
	}
}

func dnsEndpointLister(ns string) func(context.Context, metav1.ListOptions) (runtime.Object, error) {
	return func(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
		return externaldnsCRDClient.Get().
			Resource("dnsendpoints").
			Namespace(ns).
			VersionedParams(&opts, metav1.ParameterCodec).
			Do(ctx).
			Get()
	}
}

func dnsEndpointTargetIndexFunc(obj interface{}) ([]string, error) {
	dnsEndpoint, ok := obj.(*externaldnsv1.DNSEndpoint)
	if !ok {
		return []string{}, nil
	}

	if checkIgnoreLabel(dnsEndpoint.Labels) {
		log.Debugf("Ignoring dnsEndpoint %s due to %s label", dnsEndpoint.Name, ignoreLabelKey)
		return []string{}, nil
	}

	var hostnames []string
	for _, endpoint := range dnsEndpoint.Spec.Endpoints {
		log.Debugf("Adding index %s for DNSEndpoint %s", endpoint.DNSName, dnsEndpoint.Name)
		hostnames = append(hostnames, endpoint.DNSName)
	}
	return hostnames, nil
}

// dnsEndpointObjects returns all DNSEndpoint objects indexed under any of the keys.
func dnsEndpointObjects(ctrl cache.SharedIndexInformer, indexKeys []string) []interface{} {
	var objs []interface{}
	for _, key := range indexKeys {
		obj, _ := ctrl.GetIndexer().ByIndex(externalDNSHostnameIndex, strings.ToLower(key))
		objs = append(objs, obj...)
	}
	return objs
}

func lookupDNSEndpointRecords(ctrl cache.SharedIndexInformer) lookupRecordFunc {
	return func(indexKeys []string) (records []dns.RR) {
		for _, obj := range dnsEndpointObjects(ctrl, indexKeys) {
			dnsEndpoint, _ := obj.(*externaldnsv1.DNSEndpoint)
			if dnsEndpoint == nil {
				continue
			}
			for _, endpoint := range dnsEndpoint.Spec.Endpoints {
				if endpoint == nil {
					continue
				}
				for _, target := range endpoint.Targets {
					record, err := parseDNSEndpointRecord(endpoint.RecordType, endpoint.DNSName, target)
					if err != nil {
						log.Debugf("Ignoring invalid %s target %q for DNSEndpoint %s: %v", endpoint.RecordType, target, dnsEndpoint.Name, err)
						continue
					}
					records = append(records, record)
				}
			}
		}
		return records
	}
}

func parseDNSEndpointRecord(recordType, name, target string) (dns.RR, error) {
	if _, ok := dns.IsDomainName(name); !ok {
		return nil, fmt.Errorf("invalid DNS name %q", name)
	}
	if strings.ContainsAny(target, "\r\n") {
		return nil, fmt.Errorf("target contains a line break")
	}

	header := dns.RR_Header{
		Name:   dns.Fqdn(name),
		Rrtype: dns.StringToType[strings.ToUpper(recordType)],
		Class:  dns.ClassINET,
		Ttl:    ttlDefault,
	}
	if strings.EqualFold(recordType, "TXT") {
		return &dns.TXT{Hdr: header, Txt: split255(target)}, nil
	}

	record, err := dns.NewRR(fmt.Sprintf("%s %d IN %s %s", header.Name, header.Ttl, recordType, target))
	if err != nil {
		return nil, err
	}
	return record, nil
}
