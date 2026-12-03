package infra

import (
	"hash/fnv"
	"sort"
	"sync"
	"time"
)

type Node struct {
	ID       string
	Address  string
	Healthy  bool
	LastSeen time.Time
}
type Cluster struct {
	mu    sync.RWMutex
	nodes map[string]Node
}

func NewCluster() *Cluster          { return &Cluster{nodes: map[string]Node{}} }
func (c *Cluster) Upsert(node Node) { c.mu.Lock(); defer c.mu.Unlock(); c.nodes[node.ID] = node }
func (c *Cluster) Remove(id string) { c.mu.Lock(); defer c.mu.Unlock(); delete(c.nodes, id) }
func (c *Cluster) HealthyNodes() []Node {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]Node, 0)
	for _, node := range c.nodes {
		if node.Healthy && (node.LastSeen.IsZero() || time.Since(node.LastSeen) < 30*time.Second) {
			out = append(out, node)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
func (c *Cluster) Owner(key string) (Node, bool) {
	nodes := c.HealthyNodes()
	if len(nodes) == 0 {
		return Node{}, false
	}
	var owner Node
	var best uint32
	for i, node := range nodes {
		h := fnv.New32a()
		_, _ = h.Write([]byte(key))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(node.ID))
		score := h.Sum32()
		if i == 0 || score > best {
			best, owner = score, node
		}
	}
	return owner, true
}

func (c *Cluster) Heartbeat(id string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	node, ok := c.nodes[id]
	if !ok {
		return false
	}
	node.Healthy, node.LastSeen = true, now
	c.nodes[id] = node
	return true
}

func (c *Cluster) Leader() (Node, bool) {
	nodes := c.HealthyNodes()
	if len(nodes) == 0 {
		return Node{}, false
	}
	return nodes[0], true
}

type ClusterRuntime struct {
	Cluster *Cluster
	mu      sync.Mutex
	queues  map[string][]Update
	state   map[string][]byte
}

func NewClusterRuntime(cluster *Cluster) *ClusterRuntime {
	return &ClusterRuntime{Cluster: cluster, queues: map[string][]Update{}, state: map[string][]byte{}}
}

func (r *ClusterRuntime) Enqueue(key string, update Update) (Node, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Cluster == nil {
		return Node{}, false
	}
	node, ok := r.Cluster.Owner(key)
	if !ok {
		return Node{}, false
	}
	update.RoutingKey = key
	r.queues[node.ID] = append(r.queues[node.ID], update)
	return node, true
}

func (r *ClusterRuntime) Drain(nodeID string, limit int) []Update {
	r.mu.Lock()
	defer r.mu.Unlock()
	items := r.queues[nodeID]
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	result := append([]Update(nil), items...)
	r.queues[nodeID] = append([]Update(nil), r.queues[nodeID][len(items):]...)
	return result
}

func (r *ClusterRuntime) Failover(deadID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	items := r.queues[deadID]
	delete(r.queues, deadID)
	if r.Cluster == nil {
		return 0
	}
	for _, item := range items {
		node, ok := r.Cluster.Owner(item.RoutingKey)
		if ok && node.ID != deadID {
			r.queues[node.ID] = append(r.queues[node.ID], item)
		}
	}
	return len(items)
}

func (r *ClusterRuntime) PutState(key string, value []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state[key] = append([]byte(nil), value...)
}

func (r *ClusterRuntime) GetState(key string) ([]byte, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	value, ok := r.state[key]
	return append([]byte(nil), value...), ok
}
