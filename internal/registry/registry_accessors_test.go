package registry

import "slices"

// Names 按配置顺序返回集群名。
func (r *Registry) Names() []string { return slices.Clone(r.order) }

// Len 返回集群数量。
func (r *Registry) Len() int { return len(r.clusters) }
