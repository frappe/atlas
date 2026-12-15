// Package topology reads the host NUMA, L3 cache and core layout from sysfs.
package topology

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// kibibytesPerMiB converts the kB values in a node meminfo file to MiB.
const kibibytesPerMiB = 1024

// Topology is the NUMA, L3 cache and core layout of the host. metald reads it once at startup.
type Topology struct {
	// Nodes are sorted by ID. A memory-only node has no cache groups.
	Nodes []Node `json:"nodes"`
}

// Node is one NUMA node: a set of CPUs and the memory attached to them.
type Node struct {
	ID int `json:"id"`

	// MemoryMiB is MemTotal of the node, not its free memory.
	MemoryMiB int `json:"memory_mib"`

	// CacheGroups are sorted by ID.
	CacheGroups []CacheGroup `json:"cache_groups"`
}

// CacheGroup is the cores of one node that share one L3 cache.
// A node ID and a cache ID together name a group.
type CacheGroup struct {
	// ID is the kernel's L3 cache ID. It is unique only within its node:
	// with Sub-NUMA Clustering, the groups of 2 nodes share one ID.
	ID int `json:"id"`

	// Cores are sorted by their first CPU.
	Cores []Core `json:"cores"`
}

// Core is one physical core.
type Core struct {
	// CPUs are the online SMT siblings of the core, sorted.
	CPUs []int `json:"cpus"`
}

// CPUs returns the online CPUs in topology order: node, cache group, core.
func (topology Topology) CPUs() []int {
	var cpus []int
	for _, node := range topology.Nodes {
		for _, group := range node.CacheGroups {
			for _, core := range group.Cores {
				cpus = append(cpus, core.CPUs...)
			}
		}
	}

	return cpus
}

// Read reads the topology under sysRoot, which is "/sys" on a host.
func Read(sysRoot string) (Topology, error) {
	systemDirectory := filepath.Join(sysRoot, "devices", "system")

	// Offline CPUs have no cache or topology files, so every CPU list is filtered by this set.
	onlineCPUs, err := readCPUList(filepath.Join(systemDirectory, "cpu", "online"))
	if err != nil {
		return Topology{}, err
	}
	online := make(map[int]bool, len(onlineCPUs))
	for _, cpu := range onlineCPUs {
		online[cpu] = true
	}

	nodeIDs, err := readCPUList(filepath.Join(systemDirectory, "node", "online"))
	if err != nil {
		return Topology{}, err
	}

	var topology Topology
	for _, nodeID := range nodeIDs {
		node, err := readNode(systemDirectory, nodeID, online)
		if err != nil {
			return Topology{}, fmt.Errorf("node %d: %w", nodeID, err)
		}
		topology.Nodes = append(topology.Nodes, node)
	}

	if err := topology.checkEachCPUOnce(onlineCPUs); err != nil {
		return Topology{}, err
	}

	return topology, nil
}

// checkEachCPUOnce fails when an online CPU is missing from the map or appears in it twice.
func (topology Topology) checkEachCPUOnce(onlineCPUs []int) error {
	counts := make(map[int]int, len(onlineCPUs))
	for _, node := range topology.Nodes {
		for _, group := range node.CacheGroups {
			for _, core := range group.Cores {
				for _, cpu := range core.CPUs {
					counts[cpu]++
				}
			}
		}
	}

	for _, cpu := range onlineCPUs {
		switch counts[cpu] {
		case 0:
			return fmt.Errorf("cpu %d: no NUMA node lists this online CPU", cpu)
		case 1:
		default:
			return fmt.Errorf("cpu %d: listed in more than one NUMA node or core", cpu)
		}
	}

	return nil
}

// readNode reads the memory and the cache groups of one node.
func readNode(systemDirectory string, id int, online map[int]bool) (Node, error) {
	nodeDirectory := filepath.Join(systemDirectory, "node", "node"+strconv.Itoa(id))

	memoryMiB, err := readNodeMemoryMiB(filepath.Join(nodeDirectory, "meminfo"))
	if err != nil {
		return Node{}, err
	}

	cpus, err := readCPUList(filepath.Join(nodeDirectory, "cpulist"))
	if err != nil {
		return Node{}, err
	}
	cpus = slices.DeleteFunc(cpus, func(cpu int) bool { return !online[cpu] })

	cacheGroups, err := readCacheGroups(systemDirectory, cpus, online)
	if err != nil {
		return Node{}, err
	}

	return Node{ID: id, MemoryMiB: memoryMiB, CacheGroups: cacheGroups}, nil
}

// readCacheGroups groups the CPUs of one node into cores, then the cores into L3 cache groups.
func readCacheGroups(systemDirectory string, cpus []int, online map[int]bool) ([]CacheGroup, error) {
	// Not nil, so a memory-only node logs an empty list.
	groups := []CacheGroup{}
	groupIndexes := map[int]int{}
	placed := map[int]bool{}

	// cpus is sorted, so each core is met first at its lowest CPU and cores come out sorted.
	for _, cpu := range cpus {
		if placed[cpu] {
			continue
		}

		cpuDirectory := filepath.Join(systemDirectory, "cpu", "cpu"+strconv.Itoa(cpu))
		siblings, err := readCPUList(filepath.Join(cpuDirectory, "topology", "thread_siblings_list"))
		if err != nil {
			return nil, err
		}
		siblings = slices.DeleteFunc(siblings, func(sibling int) bool { return !online[sibling] })

		cacheID, err := readL3CacheID(cpuDirectory)
		if err != nil {
			return nil, fmt.Errorf("cpu %d: %w", cpu, err)
		}

		index, found := groupIndexes[cacheID]
		if !found {
			index = len(groups)
			groupIndexes[cacheID] = index
			groups = append(groups, CacheGroup{ID: cacheID})
		}
		groups[index].Cores = append(groups[index].Cores, Core{CPUs: siblings})

		for _, sibling := range siblings {
			placed[sibling] = true
		}
	}

	slices.SortFunc(groups, func(first, second CacheGroup) int { return cmp.Compare(first.ID, second.ID) })

	return groups, nil
}

// readL3CacheID returns the ID of the level 3 cache under cpuDirectory/cache/index*.
func readL3CacheID(cpuDirectory string) (int, error) {
	cacheDirectory := filepath.Join(cpuDirectory, "cache")

	entries, err := os.ReadDir(cacheDirectory)
	if err != nil {
		return 0, err
	}

	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "index") {
			continue
		}

		indexDirectory := filepath.Join(cacheDirectory, entry.Name())
		level, err := readNumber(filepath.Join(indexDirectory, "level"))
		if err != nil {
			return 0, err
		}
		if level == 3 {
			return readNumber(filepath.Join(indexDirectory, "id"))
		}
	}

	return 0, fmt.Errorf("no L3 cache under %s", cacheDirectory)
}

// readNodeMemoryMiB reads the MemTotal line of a node meminfo file: "Node 0 MemTotal: 24466440 kB".
func readNodeMemoryMiB(path string) (int, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}

	for line := range strings.Lines(string(content)) {
		fields := strings.Fields(line)
		if len(fields) != 5 || fields[2] != "MemTotal:" || fields[4] != "kB" {
			continue
		}

		kibibytes, err := strconv.Atoi(fields[3])
		if err != nil {
			return 0, fmt.Errorf("parse %s: %w", path, err)
		}

		return kibibytes / kibibytesPerMiB, nil
	}

	return 0, fmt.Errorf("MemTotal is missing from %s", path)
}

// readNumber reads a sysfs file that holds one decimal number.
func readNumber(path string) (int, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}

	number, err := strconv.Atoi(strings.TrimSpace(string(content)))
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", path, err)
	}

	return number, nil
}

// readCPUList reads a sysfs file in the kernel list format.
func readCPUList(path string) ([]int, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	cpus, err := parseCPUList(string(content))
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}

	return cpus, nil
}

// parseCPUList parses the kernel list format "0-3,8,10-11" into sorted numbers.
// An empty list, such as the cpulist of a memory-only node, gives no numbers.
func parseCPUList(text string) ([]int, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, nil
	}

	var cpus []int
	for part := range strings.SplitSeq(text, ",") {
		first, last, isRange := strings.Cut(part, "-")
		if !isRange {
			last = first
		}

		start, startError := strconv.Atoi(first)
		end, endError := strconv.Atoi(last)
		if startError != nil || endError != nil || start > end {
			return nil, fmt.Errorf("bad CPU list part %q in %q", part, text)
		}

		for cpu := start; cpu <= end; cpu++ {
			cpus = append(cpus, cpu)
		}
	}
	slices.Sort(cpus)

	return cpus, nil
}
