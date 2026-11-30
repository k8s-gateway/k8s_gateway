package gateway

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strings"

	"github.com/coredns/coredns/plugin"
	"github.com/coredns/coredns/plugin/pkg/fall"
	"github.com/coredns/coredns/request"
	"github.com/miekg/dns"
)

type lookupFunc func(indexKeys []string) (results []netip.Addr, raws []string)
type lookupRecordFunc func(indexKeys []string) []dns.RR

type loadBalancerAddressPreference string

const (
	loadBalancerAddressPreferenceHostname loadBalancerAddressPreference = "hostname"
	loadBalancerAddressPreferenceIP       loadBalancerAddressPreference = "ip"
)

// mxRecord is a single mail exchanger entry: a preference and the FQDN of the host.
type mxRecord struct {
	Preference uint16
	Host       string
}

type resourceWithIndex struct {
	name          string
	lookup        lookupFunc
	lookupRecords lookupRecordFunc
}

// Static resources with their default noop function
var staticResources = []*resourceWithIndex{
	{name: "HTTPRoute", lookup: noop},
	{name: "TLSRoute", lookup: noop},
	{name: "GRPCRoute", lookup: noop},
	{name: "Ingress", lookup: noop},
	{name: "Service", lookup: noop},
	{name: "DNSEndpoint", lookup: noop},
	{name: "Node", lookup: noop},
}

var noop lookupFunc = func([]string) (result []netip.Addr, raws []string) { return }

var (
	ttlDefault        = uint32(60)
	ttlSOA            = uint32(60)
	defaultApex       = "dns1.kube-system"
	defaultHostmaster = "hostmaster"
	defaultSecondNS   = ""
)

// Gateway stores all runtime configuration of a plugin
type Gateway struct {
	Next                          plugin.Handler
	Zones                         []string
	Resources                     []*resourceWithIndex
	ConfiguredResources           []*string
	ttlLow                        uint32
	ttlSOA                        uint32
	Controller                    *KubeController
	apex                          string
	hostmaster                    string
	secondNS                      string
	configFile                    string
	configContext                 string
	nodeAddressType               string
	loadBalancerAddressPreference loadBalancerAddressPreference
	ExternalAddrFunc              func(request.Request) []dns.RR
	resourceFilters               ResourceFilters

	Fall fall.F
}

type ResourceFilters struct {
	ingressClasses        []string
	gatewayClasses        []string
	serviceLabelSelectors []string
}

// Create a new Gateway instance
func newGateway() *Gateway {
	// Clone staticResources so each Gateway owns its own lookup function entries,
	// preventing cross-Gateway mutation when kubernetes.go wires per-instance lookups.
	resources := make([]*resourceWithIndex, len(staticResources))
	for i, r := range staticResources {
		clone := *r
		resources[i] = &clone
	}
	return &Gateway{
		Resources:                     resources,
		ConfiguredResources:           []*string{},
		ttlLow:                        ttlDefault,
		ttlSOA:                        ttlSOA,
		apex:                          defaultApex,
		secondNS:                      defaultSecondNS,
		hostmaster:                    defaultHostmaster,
		nodeAddressType:               "InternalIP",
		loadBalancerAddressPreference: loadBalancerAddressPreferenceHostname,
	}
}

func (gw *Gateway) lookupResource(resource string) *resourceWithIndex {
	for _, r := range gw.Resources {
		if r.name == resource {
			return r
		}
	}
	return nil
}

// Update resources in the Gateway based on provided configuration
func (gw *Gateway) updateResources(newResources []string) {
	log.Infof("updating resources with: %v", newResources)
	gw.Resources = nil // Clear existing resources

	// Build a map of cloned resource entries from staticResources so that each
	// Gateway instance owns its own resourceWithIndex structs and per-instance
	// lookup functions wired by kubernetes.go do not mutate the shared slice.
	resourceLookup := make(map[string]*resourceWithIndex)
	for _, resource := range staticResources {
		clone := *resource
		resourceLookup[resource.name] = &clone
	}

	// Populate gw.Resources based on newResources
	for _, name := range newResources {
		if resource, exists := resourceLookup[name]; exists {
			log.Debugf("adding resource: %s", resource.name)
			gw.Resources = append(gw.Resources, resource)
		} else {
			log.Warningf("resource not found in static resources: %s", name)
		}
	}

	log.Debugf("final resources: %v", gw.Resources)
}

func (gw *Gateway) SetConfiguredResources(newResources []string) {
	gw.ConfiguredResources = make([]*string, len(newResources))
	for i, resource := range newResources {
		gw.ConfiguredResources[i] = &resource
	}
}

// ServeDNS implements the plugin.Handle interface.
func (gw *Gateway) ServeDNS(ctx context.Context, w dns.ResponseWriter, r *dns.Msg) (int, error) {
	state := request.Request{W: w, Req: r}
	//log.Infof("Incoming query %s", state.QName())

	qname := state.QName()
	zone := plugin.Zones(gw.Zones).Matches(qname)
	if zone == "" {
		log.Debugf("request %s has not matched any zones %v", qname, gw.Zones)
		return plugin.NextOrFailure(gw.Name(), gw.Next, ctx, w, r)
	}
	zone = qname[len(qname)-len(zone):] // maintain case of original query
	state.Zone = zone

	indexKeySets := gw.getQueryIndexKeySets(qname, zone)
	log.Debugf("computed Index Keys sets %v", indexKeySets)

	if !gw.Controller.HasSynced() {
		// TODO maybe there's a better way to do this? e.g. return an error back to the client?
		return dns.RcodeServerFailure, plugin.Error(thisPlugin, fmt.Errorf("could not sync required resources"))
	}

	var isRootZoneQuery bool
	for _, z := range gw.Zones {
		if state.Name() == z { // apex query
			isRootZoneQuery = true
			break
		}
		if dns.IsSubDomain(gw.apex+"."+z, state.Name()) {
			// dns subdomain test for ns. and dns. queries
			ret, err := gw.serveSubApex(state)
			return ret, err
		}
	}

	addrs, raws := gw.getMatchingAddresses(indexKeySets)
	log.Debugf("computed response addresses %v", addrs)
	log.Debugf("computed response raws %v", raws)

	records := gw.getMatchingRecords(indexKeySets)
	log.Debugf("computed response resource records %v", records)
	nameExists := len(addrs) > 0 || len(raws) > 0 || len(records) > 0

	// Fall through if no host matches
	if !nameExists && gw.Fall.Through(qname) {
		return plugin.NextOrFailure(gw.Name(), gw.Next, ctx, w, r)
	}

	m := new(dns.Msg)
	m.SetReply(state.Req)

	var ipv4Addrs []netip.Addr
	var ipv6Addrs []netip.Addr

	for _, addr := range addrs {
		if addr.Is4() {
			ipv4Addrs = append(ipv4Addrs, addr)
		}
		if addr.Is6() {
			ipv6Addrs = append(ipv6Addrs, addr)
		}
	}

	queryRecords := matchingRecords(records, state.QType(), state.Name(), gw.ttlLow)

	switch state.QType() {
	case dns.TypeA:
		var answers []dns.RR
		if isCNAMEAnswer(queryRecords) {
			answers = queryRecords
		} else {
			answers = append(gw.A(state.Name(), ipv4Addrs), queryRecords...)
		}

		if len(answers) == 0 {

			if !isRootZoneQuery && !nameExists {
				// No match, return NXDOMAIN
				m.Rcode = dns.RcodeNameError
			}

			m.Ns = []dns.RR{gw.soa(state)}

		} else {

			m.Answer = answers
		}
	case dns.TypeAAAA:
		var answers []dns.RR
		if isCNAMEAnswer(queryRecords) {
			answers = queryRecords
		} else {
			answers = append(gw.AAAA(state.Name(), ipv6Addrs), queryRecords...)
		}

		if len(answers) == 0 {

			if !isRootZoneQuery && !nameExists {
				// No match, return NXDOMAIN
				m.Rcode = dns.RcodeNameError
			}

			m.Ns = []dns.RR{gw.soa(state)}

		} else {

			m.Answer = answers
		}
	case dns.TypeTXT:
		var answers []dns.RR
		if isCNAMEAnswer(queryRecords) {
			answers = queryRecords
		} else {
			answers = append(gw.TXT(state.Name(), raws), queryRecords...)
		}

		if len(answers) == 0 {

			if !isRootZoneQuery && !nameExists {
				// No match, return NXDOMAIN
				m.Rcode = dns.RcodeNameError
			}

			m.Ns = []dns.RR{gw.soa(state)}
		} else {
			m.Answer = answers
		}
	case dns.TypeMX:
		mxs := mxRecordsFromRR(queryRecords)

		if len(mxs) == 0 {

			if len(queryRecords) > 0 {
				m.Answer = queryRecords
			} else if !isRootZoneQuery && !nameExists {
				m.Rcode = dns.RcodeNameError
				m.Ns = []dns.RR{gw.soa(state)}
			} else {
				m.Ns = []dns.RR{gw.soa(state)}
			}
		} else {
			m.Answer = gw.MX(state.Name(), mxs)
			m.Extra = gw.mxAdditional(mxs)
		}
	case dns.TypeSOA:
		if !isRootZoneQuery && len(queryRecords) > 0 {
			m.Answer = queryRecords
		} else {
			m.Answer = []dns.RR{gw.soa(state)}
		}

	case dns.TypeNS:

		if isRootZoneQuery {
			m.Answer = gw.nameservers(state)

			addr := gw.ExternalAddrFunc(state)
			for _, rr := range addr {
				rr.Header().Ttl = gw.ttlSOA
				m.Extra = append(m.Extra, rr)
			}
		} else if len(queryRecords) > 0 {
			m.Answer = queryRecords
		} else {
			m.Ns = []dns.RR{gw.soa(state)}
		}

	default:
		if len(queryRecords) > 0 {
			m.Answer = queryRecords
		} else {
			m.Ns = []dns.RR{gw.soa(state)}
		}
	}

	// Force to true to fix broken behaviour of legacy glibc `getaddrinfo`.
	// See https://github.com/coredns/coredns/pull/3573
	m.Authoritative = true

	if err := w.WriteMsg(m); err != nil {
		log.Errorf("failed to send a response: %s", err)
	}

	return dns.RcodeSuccess, nil
}

// Computes keys to look up in cache
func (gw *Gateway) getQueryIndexKeys(qName, zone string) []string {
	zonelessQuery := stripDomain(qName, zone)

	var indexKeys []string
	strippedQName := stripClosingDot(qName)
	if len(zonelessQuery) != 0 && zonelessQuery != strippedQName {
		indexKeys = []string{strippedQName, zonelessQuery}
	} else {
		indexKeys = []string{strippedQName}
	}

	return indexKeys
}

// Returns all sets of index keys that should be checked, in order, for a given
// query name and zone. The first set of keys is the most specific, and the last
// set is the most general. The first set of keys that is in the indexer should
// be used to look up the query.
func (gw *Gateway) getQueryIndexKeySets(qName, zone string) [][]string {
	specificIndexKeys := gw.getQueryIndexKeys(qName, zone)

	wildcardQName := gw.toWildcardQName(qName, zone)
	if wildcardQName == "" {
		return [][]string{specificIndexKeys}
	}

	wildcardIndexKeys := gw.getQueryIndexKeys(wildcardQName, zone)
	return [][]string{specificIndexKeys, wildcardIndexKeys}
}

// Converts a query name to a wildcard query name by replacing the first
// label with a wildcard. The wildcard query name is used to look up
// wildcard records in the indexer. If the query name is empty or
// contains no labels, an empty string is returned.
func (gw *Gateway) toWildcardQName(qName, zone string) string {
	// Indexer cache can be built from `name.namespace` without zone
	zonelessQuery := stripDomain(qName, zone)
	parts := strings.Split(zonelessQuery, ".")
	if len(parts) == 0 {
		return ""
	}

	parts[0] = "*"
	parts = append(parts, zone)
	return strings.Join(parts, ".")
}

// Gets the set of addresses associated with the first set of index keys
// that is in the indexer.
func (gw *Gateway) getMatchingAddresses(indexKeySets [][]string) ([]netip.Addr, []string) {
	// Iterate over supported resources and lookup DNS queries
	// Stop once we've found at least one match
	for _, indexKeys := range indexKeySets {
		for _, resource := range gw.Resources {
			addrs, raws := resource.lookup(indexKeys)
			if len(addrs) > 0 || len(raws) > 0 {
				return addrs, raws
			}
		}
	}

	return nil, nil
}

// getMatchingRecords returns records from the first matching index-key set.
func (gw *Gateway) getMatchingRecords(indexKeySets [][]string) []dns.RR {
	for _, indexKeys := range indexKeySets {
		var records []dns.RR
		for _, resource := range gw.Resources {
			if resource.lookupRecords == nil {
				continue
			}
			records = append(records, resource.lookupRecords(indexKeys)...)
		}
		if len(records) > 0 {
			return records
		}
	}

	return nil
}

func matchingRecords(records []dns.RR, recordType uint16, name string, ttl uint32) []dns.RR {
	var matches []dns.RR
	if recordType != dns.TypeCNAME {
		matches = matchingRecordsOfType(records, dns.TypeCNAME)
	}
	if len(matches) == 0 {
		matches = matchingRecordsOfType(records, recordType)
	}

	return recordsWithName(matches, name, ttl)
}

func recordsWithName(records []dns.RR, name string, ttl uint32) []dns.RR {
	results := make([]dns.RR, 0, len(records))
	for _, record := range records {
		copy := dns.Copy(record)
		copy.Header().Name = name
		copy.Header().Ttl = ttl
		results = append(results, copy)
	}
	return results
}

func isCNAMEAnswer(records []dns.RR) bool {
	return len(records) > 0 && records[0].Header().Rrtype == dns.TypeCNAME
}

func matchingRecordsOfType(records []dns.RR, recordType uint16) []dns.RR {
	var matches []dns.RR
	for _, record := range records {
		if record != nil && record.Header().Rrtype == recordType {
			matches = append(matches, record)
		}
	}
	return matches
}

func mxRecordsFromRR(records []dns.RR) []mxRecord {
	var mxs []mxRecord
	for _, record := range records {
		mx, ok := record.(*dns.MX)
		if !ok {
			continue
		}
		mxs = append(mxs, mxRecord{Preference: mx.Preference, Host: mx.Mx})
	}
	return mxs
}

// mxAdditional builds the additional section for an MX answer: A/AAAA records
// for every exchange host that this plugin is itself authoritative for.
func (gw *Gateway) mxAdditional(mxs []mxRecord) (extra []dns.RR) {
	seen := make(map[string]struct{})
	seenRecords := make(map[string]struct{})
	appendUnique := func(records ...dns.RR) {
		for _, record := range records {
			key := strings.ToLower(record.String())
			if _, ok := seenRecords[key]; ok {
				continue
			}
			seenRecords[key] = struct{}{}
			extra = append(extra, record)
		}
	}
	for _, mx := range mxs {
		host := dns.Fqdn(mx.Host)
		if _, ok := seen[strings.ToLower(host)]; ok {
			continue
		}
		seen[strings.ToLower(host)] = struct{}{}

		zone := plugin.Zones(gw.Zones).Matches(host)
		if zone == "" {
			continue
		}
		zone = host[len(host)-len(zone):] // maintain case of original name

		addrs, _ := gw.getMatchingAddresses(gw.getQueryIndexKeySets(host, zone))

		var ipv4Addrs, ipv6Addrs []netip.Addr
		for _, addr := range addrs {
			if addr.Is4() {
				ipv4Addrs = append(ipv4Addrs, addr)
			}
			if addr.Is6() {
				ipv6Addrs = append(ipv6Addrs, addr)
			}
		}
		appendUnique(gw.A(host, ipv4Addrs)...)
		appendUnique(gw.AAAA(host, ipv6Addrs)...)

		records := gw.getMatchingRecords(gw.getQueryIndexKeySets(host, zone))
		appendUnique(recordsWithName(matchingRecordsOfType(records, dns.TypeA), host, gw.ttlLow)...)
		appendUnique(recordsWithName(matchingRecordsOfType(records, dns.TypeAAAA), host, gw.ttlLow)...)
	}
	return extra
}

// Name implements the Handler interface.
func (gw *Gateway) Name() string { return thisPlugin }

// A does the A-record lookup in ingress indexer
func (gw *Gateway) A(name string, results []netip.Addr) (records []dns.RR) {
	dup := make(map[string]struct{})
	for _, result := range results {
		if _, ok := dup[result.String()]; !ok {
			dup[result.String()] = struct{}{}
			records = append(records, &dns.A{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: gw.ttlLow}, A: net.ParseIP(result.String())})
		}
	}
	return records
}

func (gw *Gateway) AAAA(name string, results []netip.Addr) (records []dns.RR) {
	dup := make(map[string]struct{})
	for _, result := range results {
		if _, ok := dup[result.String()]; !ok {
			dup[result.String()] = struct{}{}
			records = append(records, &dns.AAAA{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: gw.ttlLow}, AAAA: net.ParseIP(result.String())})
		}
	}
	return records
}

func (gw *Gateway) TXT(name string, results []string) (records []dns.RR) {
	dup := make(map[string]struct{})
	for _, result := range results {
		if _, ok := dup[result]; !ok {
			dup[result] = struct{}{}
			records = append(records, &dns.TXT{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: gw.ttlLow}, Txt: split255(result)})
		}
	}

	return records
}

// MX builds MX records, skipping duplicate preference/host pairs.
func (gw *Gateway) MX(name string, results []mxRecord) (records []dns.RR) {
	dup := make(map[mxRecord]struct{})
	for _, result := range results {
		key := mxRecord{Preference: result.Preference, Host: strings.ToLower(result.Host)}
		if _, ok := dup[key]; !ok {
			dup[key] = struct{}{}
			records = append(records, &dns.MX{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeMX, Class: dns.ClassINET, Ttl: gw.ttlLow}, Preference: result.Preference, Mx: dns.Fqdn(result.Host)})
		}
	}
	return records
}

// SelfAddress returns the address of the local k8s_gateway service
func (gw *Gateway) SelfAddress(state request.Request) (records []dns.RR) {

	var addrs1, addrs2 []netip.Addr
	for _, resource := range gw.Resources {
		results, raws := resource.lookup([]string{gw.apex})
		_ = raws
		if len(results) > 0 {
			addrs1 = append(addrs1, results...)
		}
		results, raws = resource.lookup([]string{gw.secondNS})
		_ = raws
		if len(results) > 0 {
			addrs2 = append(addrs2, results...)
		}
	}

	records = append(records, gw.A(gw.apex+"."+state.Zone, addrs1)...)

	if state.QType() == dns.TypeNS {
		records = append(records, gw.A(gw.secondNS+"."+state.Zone, addrs2)...)
	}

	return records
	//return records
}

// Strips the zone from FQDN and return a hostname
func stripDomain(qname, zone string) string {
	hostname := qname[:len(qname)-len(zone)]
	return stripClosingDot(hostname)
}

// Strips the closing dot unless it's "."
func stripClosingDot(s string) string {
	if len(s) > 1 {
		return strings.TrimSuffix(s, ".")
	}
	return s
}

// src: https://github.com/coredns/coredns/blob/0aee758833cabb1ec89756a698c52b83bbbdc587/plugin/etcd/msg/service.go#L145
// Split255 splits a string into 255 byte chunks.
func split255(s string) []string {
	if len(s) < 255 {
		return []string{s}
	}
	sx := []string{}
	p, i := 0, 255
	for {
		if i > len(s) {
			sx = append(sx, s[p:])
			break
		}
		sx = append(sx, s[p:i])
		p, i = p+255, i+255
	}

	return sx
}
