// Package ring decides which canvas node owns which chunk.
//
// Nodes and chunks are hashed onto a circle, and a chunk belongs to the first
// node clockwise from it. Adding or removing a node moves only a share of the
// chunks. With "hash mod number of nodes", nearly all of them would move.
package ring

import (
	"fmt"
	"slices"

	"github.com/cespare/xxhash/v2"
)

const (
	// Each node appears many times on the circle, which evens out the gaps.
	virtualNodes = 100
	// No node takes more than its fair share plus 15%. When one is full, the
	// chunk carries on to the next node ("consistent hashing with bounded loads").
	slackPercent = 15
)

type point struct {
	hash uint64
	node string
}

// Assign maps every chunk to a node. Anyone with the same list of nodes, in any
// order, gets the same answer, so gateways and nodes agree without talking.
func Assign(nodes []string, chunks int) []string {
	owners := make([]string, chunks)
	if len(nodes) == 0 {
		return owners
	}
	var points []point
	for _, n := range nodes {
		for v := range virtualNodes {
			points = append(points, point{xxhash.Sum64String(fmt.Sprintf("%s#%d", n, v)), n})
		}
	}
	slices.SortFunc(points, func(a, b point) int {
		if a.hash != b.hash {
			if a.hash < b.hash {
				return -1
			}
			return 1
		}
		if a.node < b.node {
			return -1
		}
		return 1
	})
	total := chunks * (100 + slackPercent)
	limit := (total + 100*len(nodes) - 1) / (100 * len(nodes)) // rounded up
	load := map[string]int{}
	for c := range owners {
		h := xxhash.Sum64String(fmt.Sprintf("chunk-%d", c))
		i, _ := slices.BinarySearchFunc(points, h, func(p point, h uint64) int {
			if p.hash < h {
				return -1
			}
			if p.hash > h {
				return 1
			}
			return 0
		})
		for load[points[i%len(points)].node] >= limit {
			i++
		}
		owners[c] = points[i%len(points)].node
		load[owners[c]]++
	}
	return owners
}

// Owned lists the chunks that belong to one node.
func Owned(owners []string, node string) []int {
	var ids []int
	for id, n := range owners {
		if n == node {
			ids = append(ids, id)
		}
	}
	return ids
}
