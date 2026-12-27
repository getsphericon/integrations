package integrations

import v1 "github.com/getsphericon/integrations/gen/integration/v1"

func (op operation[Adapter, Request, Response]) undeclared(provider Provider, manifest *v1.ProviderManifest) string {
	if _, implements := provider.(Adapter); !implements || op.byMethod || op.declared(manifest) {
		return ""
	}
	return manifest.GetProviderId() + " " + op.name
}

// Undeclared lists the methods of the adapters of registry that their manifests do not declare.
func Undeclared(registry *Registry) []string {
	var names []string
	for _, entry := range registry.providers {
		for _, op := range operations {
			if name := op.(interface {
				undeclared(provider Provider, manifest *v1.ProviderManifest) string
			}).undeclared(entry.provider, entry.manifest); name != "" {
				names = append(names, name)
			}
		}
	}
	return names
}
