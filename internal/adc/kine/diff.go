package kine

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/google/go-cmp/cmp"

	"github.com/apache/apisix-ingress-controller/api/adc"
	"github.com/apache/apisix-ingress-controller/internal/controller/label"
)

// EventType represents the type of change event
type EventType string

const (
	EventTypeCreate EventType = "CREATE"
	EventTypeUpdate EventType = "UPDATE"
	EventTypeDelete EventType = "DELETE"
)

// ResourceType represents the type of Kine resource
type ResourceType string

const (
	ResourceTypeRoute      ResourceType = "routes"
	ResourceTypeService    ResourceType = "services"
	ResourceTypeUpstream   ResourceType = "upstreams"
	ResourceTypeSSL        ResourceType = "ssls"
	ResourceTypeGlobalRule ResourceType = "global_rules"
)

// Event represents a change event for a resource
type Event struct {
	Type         EventType    `json:"type"`
	ResourceType ResourceType `json:"resourceType"`
	ResourceID   string       `json:"resourceId"`
	ResourceName string       `json:"resourceName"`
	ParentID     string       `json:"parentId,omitempty"`
	OldValue     any          `json:"oldValue,omitempty"`
	NewValue     any          `json:"newValue,omitempty"`
}

// DiffOptions contains options for diff operation
type DiffOptions struct {
	Labels map[string]string
	Types  []string
}

// Differ interface for comparing resources and generating events
type Differ interface {
	// Diff compares resources and generates events
	Diff(newResources *TransferredResources, opts *DiffOptions) ([]Event, error)
}

// TransferredResources contains all transferred Kine resources
type TransferredResources struct {
	Routes      []*Route
	Services    []*Service
	Upstreams   []*Upstream
	SSLs        []*SSL
	GlobalRules []*GlobalRule
}

// differ implements the Differ interface
type differ struct {
	cache Cache
}

// NewDiffer creates a new Differ instance
func NewDiffer(cache Cache) Differ {
	return &differ{
		cache: cache,
	}
}

// Diff compares resources and generates events
func (d *differ) Diff(newResources *TransferredResources, opts *DiffOptions) ([]Event, error) {
	var events []Event

	// Filter resource types to diff
	typesToDiff := make(map[string]bool)
	if opts != nil && len(opts.Types) > 0 {
		for _, t := range opts.Types {
			typesToDiff[t] = true
		}
	}

	// Build KindSelector from labels only when at least one kind/namespace/name
	// label is present. Unrelated labels (such as managed-by) must not create
	// an empty KindLabelSelector, which would match nothing in the cache index.
	var listOpts []ListOption
	if opts != nil && len(opts.Labels) > 0 {
		kind := opts.Labels[label.LabelKind]
		namespace := opts.Labels[label.LabelNamespace]
		name := opts.Labels[label.LabelName]
		if kind != "" || namespace != "" || name != "" {
			kindSelector := &KindLabelSelector{
				Kind:      kind,
				Namespace: namespace,
				Name:      name,
			}
			listOpts = append(listOpts, kindSelector)
		}
	}

	// Diff routes
	if len(typesToDiff) == 0 || typesToDiff[string(ResourceTypeRoute)] {
		routeEvents, err := d.diffRoutes(newResources.Routes, listOpts)
		if err != nil {
			return nil, fmt.Errorf("failed to diff routes: %w", err)
		}
		events = append(events, routeEvents...)
	}

	// Diff services
	if len(typesToDiff) == 0 || typesToDiff[string(ResourceTypeService)] {
		serviceEvents, err := d.diffServices(newResources.Services, listOpts)
		if err != nil {
			return nil, fmt.Errorf("failed to diff services: %w", err)
		}
		events = append(events, serviceEvents...)
	}

	// Diff upstreams
	if len(typesToDiff) == 0 || typesToDiff[string(ResourceTypeUpstream)] {
		upstreamEvents, err := d.diffUpstreams(newResources.Upstreams, listOpts)
		if err != nil {
			return nil, fmt.Errorf("failed to diff upstreams: %w", err)
		}
		events = append(events, upstreamEvents...)
	}

	// Diff SSLs
	if len(typesToDiff) == 0 || typesToDiff[string(ResourceTypeSSL)] {
		sslEvents, err := d.diffSSLs(newResources.SSLs, listOpts)
		if err != nil {
			return nil, fmt.Errorf("failed to diff ssls: %w", err)
		}
		events = append(events, sslEvents...)
	}

	// Diff global rules
	if len(typesToDiff) == 0 || typesToDiff[string(ResourceTypeGlobalRule)] {
		globalRuleEvents, err := d.diffGlobalRules(newResources.GlobalRules, listOpts)
		if err != nil {
			return nil, fmt.Errorf("failed to diff global rules: %w", err)
		}
		events = append(events, globalRuleEvents...)
	}

	// Sort events by execution order
	sortEvents(events)

	return events, nil
}

// diffRoutes compares new routes with cached routes
func (d *differ) diffRoutes(newRoutes []*Route, listOpts []ListOption) ([]Event, error) {
	// Get cached routes
	cachedRoutes, err := d.cache.ListRoutes(listOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to list cached routes: %w", err)
	}

	// Build maps for comparison
	newMap := make(map[string]*Route)
	for _, route := range newRoutes {
		newMap[route.ID] = route
	}

	cachedMap := make(map[string]*Route)
	for _, route := range cachedRoutes {
		cachedMap[route.ID] = route
	}

	var events []Event

	// Find CREATE and UPDATE events
	for id, newRoute := range newMap {
		if cachedRoute, exists := cachedMap[id]; exists {
			// Check if update is needed
			if !areRoutesEqual(cachedRoute, newRoute) {
				events = append(events, Event{
					Type:         EventTypeUpdate,
					ResourceType: ResourceTypeRoute,
					ResourceID:   id,
					ResourceName: newRoute.Name,
					OldValue:     cachedRoute,
					NewValue:     newRoute,
				})
			}
		} else {
			// Create new route
			events = append(events, Event{
				Type:         EventTypeCreate,
				ResourceType: ResourceTypeRoute,
				ResourceID:   id,
				ResourceName: newRoute.Name,
				NewValue:     newRoute,
			})
		}
	}

	// Find DELETE events
	for id, cachedRoute := range cachedMap {
		if _, exists := newMap[id]; !exists {
			events = append(events, Event{
				Type:         EventTypeDelete,
				ResourceType: ResourceTypeRoute,
				ResourceID:   id,
				ResourceName: cachedRoute.Name,
				OldValue:     cachedRoute,
			})
		}
	}

	return events, nil
}

// diffServices compares new services with cached services
func (d *differ) diffServices(newServices []*Service, listOpts []ListOption) ([]Event, error) {
	// Get cached services
	cachedServices, err := d.cache.ListServices(listOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to list cached services: %w", err)
	}

	// Build maps for comparison
	newMap := make(map[string]*Service)
	for _, service := range newServices {
		newMap[service.ID] = service
	}

	cachedMap := make(map[string]*Service)
	for _, service := range cachedServices {
		cachedMap[service.ID] = service
	}

	var events []Event

	// Find CREATE and UPDATE events
	for id, newService := range newMap {
		if cachedService, exists := cachedMap[id]; exists {
			// Check if update is needed
			if !areServicesEqual(cachedService, newService) {
				events = append(events, Event{
					Type:         EventTypeUpdate,
					ResourceType: ResourceTypeService,
					ResourceID:   id,
					ResourceName: newService.Name,
					OldValue:     cachedService,
					NewValue:     newService,
				})
			}
		} else {
			// Create new service
			events = append(events, Event{
				Type:         EventTypeCreate,
				ResourceType: ResourceTypeService,
				ResourceID:   id,
				ResourceName: newService.Name,
				NewValue:     newService,
			})
		}
	}

	// Find DELETE events
	for id, cachedService := range cachedMap {
		if _, exists := newMap[id]; !exists {
			events = append(events, Event{
				Type:         EventTypeDelete,
				ResourceType: ResourceTypeService,
				ResourceID:   id,
				ResourceName: cachedService.Name,
				OldValue:     cachedService,
			})
		}
	}

	return events, nil
}

// diffUpstreams compares new upstreams with cached upstreams
func (d *differ) diffUpstreams(newUpstreams []*Upstream, listOpts []ListOption) ([]Event, error) {
	// Get cached upstreams
	cachedUpstreams, err := d.cache.ListUpstreams(listOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to list cached upstreams: %w", err)
	}

	// Build maps for comparison
	newMap := make(map[string]*Upstream)
	for _, upstream := range newUpstreams {
		newMap[upstream.ID] = upstream
	}

	cachedMap := make(map[string]*Upstream)
	for _, upstream := range cachedUpstreams {
		cachedMap[upstream.ID] = upstream
	}

	var events []Event

	// Find CREATE and UPDATE events
	for id, newUpstream := range newMap {
		if cachedUpstream, exists := cachedMap[id]; exists {
			// Check if update is needed
			if !areUpstreamsEqual(cachedUpstream, newUpstream) {
				events = append(events, Event{
					Type:         EventTypeUpdate,
					ResourceType: ResourceTypeUpstream,
					ResourceID:   id,
					ResourceName: newUpstream.Name,
					OldValue:     cachedUpstream,
					NewValue:     newUpstream,
				})
			}
		} else {
			// Create new upstream
			events = append(events, Event{
				Type:         EventTypeCreate,
				ResourceType: ResourceTypeUpstream,
				ResourceID:   id,
				ResourceName: newUpstream.Name,
				NewValue:     newUpstream,
			})
		}
	}

	// Find DELETE events
	for id, cachedUpstream := range cachedMap {
		if _, exists := newMap[id]; !exists {
			events = append(events, Event{
				Type:         EventTypeDelete,
				ResourceType: ResourceTypeUpstream,
				ResourceID:   id,
				ResourceName: cachedUpstream.Name,
				OldValue:     cachedUpstream,
			})
		}
	}

	return events, nil
}

// diffSSLs compares new SSLs with cached SSLs
func (d *differ) diffSSLs(newSSLs []*SSL, listOpts []ListOption) ([]Event, error) {
	// Get cached SSLs
	cachedSSLs, err := d.cache.ListSSL(listOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to list cached ssls: %w", err)
	}

	// Build maps for comparison
	newMap := make(map[string]*SSL)
	for _, ssl := range newSSLs {
		newMap[ssl.ID] = ssl
	}

	cachedMap := make(map[string]*SSL)
	for _, ssl := range cachedSSLs {
		cachedMap[ssl.ID] = ssl
	}

	var events []Event

	// Find CREATE and UPDATE events
	for id, newSSL := range newMap {
		if cachedSSL, exists := cachedMap[id]; exists {
			// Check if update is needed
			if !areSSLsEqual(cachedSSL, newSSL) {
				events = append(events, Event{
					Type:         EventTypeUpdate,
					ResourceType: ResourceTypeSSL,
					ResourceID:   id,
					ResourceName: newSSL.Name,
					OldValue:     cachedSSL,
					NewValue:     newSSL,
				})
			}
		} else {
			// Create new SSL
			events = append(events, Event{
				Type:         EventTypeCreate,
				ResourceType: ResourceTypeSSL,
				ResourceID:   id,
				ResourceName: newSSL.Name,
				NewValue:     newSSL,
			})
		}
	}

	// Find DELETE events
	for id, cachedSSL := range cachedMap {
		if _, exists := newMap[id]; !exists {
			events = append(events, Event{
				Type:         EventTypeDelete,
				ResourceType: ResourceTypeSSL,
				ResourceID:   id,
				ResourceName: cachedSSL.Name,
				OldValue:     cachedSSL,
			})
		}
	}

	return events, nil
}

// diffGlobalRules compares new global rules with cached global rules
func (d *differ) diffGlobalRules(newGlobalRules []*GlobalRule, _ []ListOption) ([]Event, error) {
	// Get cached global rules - note: global rules don't support label filtering
	cachedGlobalRules, err := d.cache.ListGlobalRules()
	if err != nil {
		return nil, fmt.Errorf("failed to list cached global rules: %w", err)
	}

	// Build maps for comparison
	newMap := make(map[string]*GlobalRule)
	for _, rule := range newGlobalRules {
		newMap[rule.ID] = rule
	}

	cachedMap := make(map[string]*GlobalRule)
	for _, rule := range cachedGlobalRules {
		cachedMap[rule.ID] = rule
	}

	var events []Event

	// Find CREATE and UPDATE events
	for id, newRule := range newMap {
		if cachedRule, exists := cachedMap[id]; exists {
			// Check if update is needed
			if !areGlobalRulesEqual(cachedRule, newRule) {
				events = append(events, Event{
					Type:         EventTypeUpdate,
					ResourceType: ResourceTypeGlobalRule,
					ResourceID:   id,
					ResourceName: id, // GlobalRule uses ID as name
					OldValue:     cachedRule,
					NewValue:     newRule,
				})
			}
		} else {
			// Create new global rule
			events = append(events, Event{
				Type:         EventTypeCreate,
				ResourceType: ResourceTypeGlobalRule,
				ResourceID:   id,
				ResourceName: id,
				NewValue:     newRule,
			})
		}
	}

	// Find DELETE events
	for id, cachedRule := range cachedMap {
		if _, exists := newMap[id]; !exists {
			events = append(events, Event{
				Type:         EventTypeDelete,
				ResourceType: ResourceTypeGlobalRule,
				ResourceID:   id,
				ResourceName: id,
				OldValue:     cachedRule,
			})
		}
	}

	return events, nil
}

// Comparison functions for different resource types

// areRoutesEqual compares two routes for equality using go-cmp
func areRoutesEqual(a, b *Route) bool {
	return cmp.Equal(a, b)
}

// areServicesEqual compares two services for equality using go-cmp
func areServicesEqual(a, b *Service) bool {
	return cmp.Equal(a, b)
}

// areUpstreamsEqual compares two upstreams for equality using go-cmp
func areUpstreamsEqual(a, b *Upstream) bool {
	return cmp.Equal(a, b)
}

// areSSLsEqual compares two SSLs for equality using go-cmp
func areSSLsEqual(a, b *SSL) bool {
	return cmp.Equal(a, b)
}

// areGlobalRulesEqual compares two global rules for equality using go-cmp
func areGlobalRulesEqual(a, b *GlobalRule) bool {
	return cmp.Equal(a, b)
}

// sortEvents sorts events by execution order so an event batch never strands
// a reference in the middle of the batch:
// 1. CREATE events in dependency order (GlobalRule -> SSL -> Upstream -> Service -> Route)
// 2. UPDATE events in dependency order (Upstream -> Service -> Route -> SSL -> GlobalRule)
// 3. DELETE events last in reverse dependency order (Route -> Service -> Upstream -> SSL -> GlobalRule)
func sortEvents(events []Event) {
	createOrder := map[ResourceType]int{
		ResourceTypeGlobalRule: 0,
		ResourceTypeSSL:        1,
		ResourceTypeUpstream:   2,
		ResourceTypeService:    3,
		ResourceTypeRoute:      4,
	}
	updateOrder := map[ResourceType]int{
		ResourceTypeUpstream:   0,
		ResourceTypeService:    1,
		ResourceTypeRoute:      2,
		ResourceTypeSSL:        3,
		ResourceTypeGlobalRule: 4,
	}
	deleteOrder := map[ResourceType]int{
		ResourceTypeRoute:      0,
		ResourceTypeService:    1,
		ResourceTypeUpstream:   2,
		ResourceTypeSSL:        3,
		ResourceTypeGlobalRule: 4,
	}

	sort.SliceStable(events, func(i, j int) bool {
		ei, ej := events[i], events[j]
		if ei.Type != ej.Type {
			return eventTypePriority(ei.Type) < eventTypePriority(ej.Type)
		}
		switch ei.Type {
		case EventTypeCreate:
			return createOrder[ei.ResourceType] < createOrder[ej.ResourceType]
		case EventTypeUpdate:
			return updateOrder[ei.ResourceType] < updateOrder[ej.ResourceType]
		case EventTypeDelete:
			return deleteOrder[ei.ResourceType] < deleteOrder[ej.ResourceType]
		default:
			return false
		}
	})
}

// eventTypePriority returns the priority of an event type
func eventTypePriority(et EventType) int {
	switch et {
	case EventTypeCreate:
		return 0
	case EventTypeUpdate:
		return 1
	case EventTypeDelete:
		return 2
	default:
		return 3
	}
}

// MarshalTransferredResources serializes a transferred graph into logical
// kind/id keys (e.g. "routes/<id>") and the exact JSON bytes PingSIX reads.
func MarshalTransferredResources(resources *TransferredResources) (map[string][]byte, error) {
	values := map[string][]byte{}
	add := func(kind ResourceType, id string, value any) error {
		if id == "" {
			return fmt.Errorf("%s resource has an empty id", kind)
		}
		if strings.Contains(id, "/") {
			return fmt.Errorf("%s resource id %q must not contain '/'", kind, id)
		}
		key := string(kind) + "/" + id
		if _, dup := values[key]; dup {
			return fmt.Errorf("duplicate %s resource id %q", kind, id)
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return fmt.Errorf("marshal %s/%s: %w", kind, id, err)
		}
		values[key] = raw
		return nil
	}
	if resources == nil {
		return values, nil
	}
	for _, r := range resources.Routes {
		if r != nil {
			if err := add(ResourceTypeRoute, r.ID, r); err != nil {
				return nil, err
			}
		}
	}
	for _, s := range resources.Services {
		if s != nil {
			if err := add(ResourceTypeService, s.ID, s); err != nil {
				return nil, err
			}
		}
	}
	for _, u := range resources.Upstreams {
		if u != nil {
			if err := add(ResourceTypeUpstream, u.ID, u); err != nil {
				return nil, err
			}
		}
	}
	for _, s := range resources.SSLs {
		if s != nil {
			if err := add(ResourceTypeSSL, s.ID, s); err != nil {
				return nil, err
			}
		}
	}
	for _, g := range resources.GlobalRules {
		if g != nil {
			if err := add(ResourceTypeGlobalRule, g.ID, g); err != nil {
				return nil, err
			}
		}
	}
	return values, nil
}

// TransferResources converts ADC resources to Kine resources. Resources
// PingSIX cannot represent fail closed instead of being silently ignored.
func TransferResources(resources *adc.Resources) (*TransferredResources, error) {
	if resources == nil {
		return &TransferredResources{}, nil
	}
	if len(resources.Consumers) > 0 || len(resources.ConsumerGroups) > 0 {
		return nil, fmt.Errorf("consumers/consumer groups are not supported by pingsix")
	}
	if len(resources.PluginMetadata) > 0 {
		return nil, fmt.Errorf("plugin_metadata is not supported by pingsix")
	}
	result := &TransferredResources{}

	// Transfer services (which includes routes and upstream)
	for _, adcService := range resources.Services {
		kineService, kineRoutes, kineUpstreams, err := TransferService(adcService)
		if err != nil {
			return nil, fmt.Errorf("failed to transfer service %s: %w", adcService.Name, err)
		}
		if kineService != nil {
			result.Services = append(result.Services, kineService)
		}
		result.Routes = append(result.Routes, kineRoutes...)

		result.Upstreams = append(result.Upstreams, kineUpstreams...)
	}

	// Transfer SSLs
	for _, adcSSL := range resources.SSLs {
		kineSSLs, err := TransferSSL(adcSSL)
		if err != nil {
			return nil, fmt.Errorf("failed to transfer ssl %s: %w", adcSSL.Name, err)
		}
		result.SSLs = append(result.SSLs, kineSSLs...)
	}

	// Transfer global rules
	if len(resources.GlobalRules) > 0 {
		kineGlobalRules := TransferGlobalRule(resources.GlobalRules)
		result.GlobalRules = append(result.GlobalRules, kineGlobalRules...)
	}

	return result, nil
}
