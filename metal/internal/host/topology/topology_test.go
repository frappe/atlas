package topology

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// writeSysfs writes files under a temporary sysfs root and returns the root.
func writeSysfs(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// addNode adds one NUMA node: its CPU list and its MemTotal in kB.
func addNode(files map[string]string, node int, cpus string, memoryKiB int) {
	directory := "devices/system/node/node" + strconv.Itoa(node) + "/"
	files[directory+"cpulist"] = cpus + "\n"
	files[directory+"meminfo"] = "Node " + strconv.Itoa(node) + " MemTotal:       " + strconv.Itoa(memoryKiB) + " kB\n" +
		"Node " + strconv.Itoa(node) + " MemFree:        1024 kB\n"
}

// addCPU adds one online CPU: its core siblings, an L1 cache and its L3 cache.
func addCPU(files map[string]string, cpu int, siblings string, l3ID int) {
	directory := "devices/system/cpu/cpu" + strconv.Itoa(cpu) + "/"
	files[directory+"topology/thread_siblings_list"] = siblings + "\n"
	files[directory+"cache/index0/level"] = "1\n"
	files[directory+"cache/index0/id"] = strconv.Itoa(cpu) + "\n"
	files[directory+"cache/index3/level"] = "3\n"
	files[directory+"cache/index3/id"] = strconv.Itoa(l3ID) + "\n"
}

// newHost returns the files that list the online CPUs and nodes.
func newHost(onlineCPUs, onlineNodes string) map[string]string {
	return map[string]string{
		"devices/system/cpu/online":  onlineCPUs + "\n",
		"devices/system/node/online": onlineNodes + "\n",
	}
}

// mustRead reads the topology of files and fails the test on an error.
func mustRead(t *testing.T, files map[string]string) Topology {
	t.Helper()
	topology, err := Read(writeSysfs(t, files))
	if err != nil {
		t.Fatal(err)
	}
	return topology
}

// cores builds cores from CPU lists.
func cores(cpuLists ...[]int) []Core {
	result := make([]Core, len(cpuLists))
	for index, cpus := range cpuLists {
		result[index] = Core{CPUs: cpus}
	}
	return result
}

// TestReadGroupsInterleavedCPUsByNode checks that CPUs that alternate between 2 nodes, as on a
// dual-socket Xeon, land in their own node with their real siblings and the node memory.
func TestReadGroupsInterleavedCPUsByNode(t *testing.T) {
	files := newHost("0-7", "0-1")
	addNode(files, 0, "0,2,4,6", 2097152)
	addNode(files, 1, "1,3,5,7", 4194304)
	for cpu := range 4 {
		siblings := strconv.Itoa(cpu) + "," + strconv.Itoa(cpu+4)
		addCPU(files, cpu, siblings, cpu%2)
		addCPU(files, cpu+4, siblings, cpu%2)
	}

	got := mustRead(t, files)

	want := Topology{Nodes: []Node{
		{ID: 0, MemoryMiB: 2048, CacheGroups: []CacheGroup{{ID: 0, Cores: cores([]int{0, 4}, []int{2, 6})}}},
		{ID: 1, MemoryMiB: 4096, CacheGroups: []CacheGroup{{ID: 1, Cores: cores([]int{1, 5}, []int{3, 7})}}},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("topology = %+v, want %+v", got, want)
	}
}

// TestReadSplitsANodeByL3Cache checks that one node with 2 L3 caches, as on a Ryzen 3600,
// gives 2 cache groups with the cores of each cache.
func TestReadSplitsANodeByL3Cache(t *testing.T) {
	files := newHost("0-11", "0")
	addNode(files, 0, "0-11", 16777216)
	for cpu := range 6 {
		siblings := strconv.Itoa(cpu) + "," + strconv.Itoa(cpu+6)
		addCPU(files, cpu, siblings, cpu/3)
		addCPU(files, cpu+6, siblings, cpu/3)
	}

	got := mustRead(t, files).Nodes[0].CacheGroups

	want := []CacheGroup{
		{ID: 0, Cores: cores([]int{0, 6}, []int{1, 7}, []int{2, 8})},
		{ID: 1, Cores: cores([]int{3, 9}, []int{4, 10}, []int{5, 11})},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cache groups = %+v, want %+v", got, want)
	}
}

// TestReadSplitsAnL3CacheThatSpansNodes checks that an L3 cache shared by 2 nodes, as with
// Sub-NUMA Clustering, gives one group in each node, and both groups keep the kernel's ID.
func TestReadSplitsAnL3CacheThatSpansNodes(t *testing.T) {
	files := newHost("0-3", "0-1")
	addNode(files, 0, "0-1", 1048576)
	addNode(files, 1, "2-3", 1048576)
	for cpu := range 4 {
		addCPU(files, cpu, strconv.Itoa(cpu), 0)
	}

	got := mustRead(t, files)

	want := Topology{Nodes: []Node{
		{ID: 0, MemoryMiB: 1024, CacheGroups: []CacheGroup{{ID: 0, Cores: cores([]int{0}, []int{1})}}},
		{ID: 1, MemoryMiB: 1024, CacheGroups: []CacheGroup{{ID: 0, Cores: cores([]int{2}, []int{3})}}},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("topology = %+v, want %+v", got, want)
	}
}

// TestReadSkipsOfflineCPUs checks that an offline CPU, such as an SMT sibling with SMT off,
// appears in no core, even when the node and sibling lists still name it.
func TestReadSkipsOfflineCPUs(t *testing.T) {
	files := newHost("0-3", "0")
	addNode(files, 0, "0-7", 1048576)
	for cpu := range 4 {
		addCPU(files, cpu, strconv.Itoa(cpu)+","+strconv.Itoa(cpu+4), 0)
	}

	got := mustRead(t, files).Nodes[0].CacheGroups

	want := []CacheGroup{{ID: 0, Cores: cores([]int{0}, []int{1}, []int{2}, []int{3})}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cache groups = %+v, want %+v", got, want)
	}
}

// TestReadKeepsAMemoryOnlyNode checks that a node with memory and no CPUs, such as a CXL
// memory device, stays in the map with its memory and no cache groups.
func TestReadKeepsAMemoryOnlyNode(t *testing.T) {
	files := newHost("0", "0-1")
	addNode(files, 0, "0", 1048576)
	addNode(files, 1, "", 67108864)
	addCPU(files, 0, "0", 0)

	got := mustRead(t, files).Nodes[1]

	want := Node{ID: 1, MemoryMiB: 65536, CacheGroups: []CacheGroup{}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("node = %+v, want %+v", got, want)
	}
}

// TestReadFailsWhenACPUHasNoL3Cache checks that a CPU without an L3 cache makes the whole map
// an error, not a partial map.
func TestReadFailsWhenACPUHasNoL3Cache(t *testing.T) {
	files := newHost("0-1", "0")
	addNode(files, 0, "0-1", 1048576)
	addCPU(files, 0, "0", 0)
	files["devices/system/cpu/cpu1/topology/thread_siblings_list"] = "1\n"
	files["devices/system/cpu/cpu1/cache/index0/level"] = "1\n"
	files["devices/system/cpu/cpu1/cache/index0/id"] = "1\n"

	_, err := Read(writeSysfs(t, files))

	if err == nil || !strings.Contains(err.Error(), "cpu 1: no L3 cache") {
		t.Fatalf("Read() error = %v, want a missing L3 cache error for cpu 1", err)
	}
}

// TestReadFailsWhenAnOnlineCPUHasNoNode checks that an online CPU that no node lists makes the
// map an error, because later pinning would never use that CPU.
func TestReadFailsWhenAnOnlineCPUHasNoNode(t *testing.T) {
	files := newHost("0-3", "0")
	addNode(files, 0, "0-2", 1048576)
	for cpu := range 4 {
		addCPU(files, cpu, strconv.Itoa(cpu), 0)
	}

	_, err := Read(writeSysfs(t, files))

	if err == nil || !strings.Contains(err.Error(), "cpu 3: no NUMA node lists this online CPU") {
		t.Fatalf("Read() error = %v, want a missing node error for cpu 3", err)
	}
}

// TestReadFailsWhenASiblingIsOnAnotherNode checks that a core whose siblings sit on 2 nodes makes
// the map an error, because a pinned VM would then span nodes.
func TestReadFailsWhenASiblingIsOnAnotherNode(t *testing.T) {
	files := newHost("0-1", "0-1")
	addNode(files, 0, "0", 1048576)
	addNode(files, 1, "1", 1048576)
	addCPU(files, 0, "0,1", 0)
	addCPU(files, 1, "0,1", 1)

	_, err := Read(writeSysfs(t, files))

	if err == nil || !strings.Contains(err.Error(), "listed in more than one NUMA node or core") {
		t.Fatalf("Read() error = %v, want a CPU listed twice error", err)
	}
}

// TestParseCPUList checks that the kernel list format parses into sorted numbers and that a
// malformed part fails instead of being skipped.
func TestParseCPUList(t *testing.T) {
	tests := []struct {
		text    string
		want    []int
		isError bool
	}{
		{text: "0-3,8,10-11", want: []int{0, 1, 2, 3, 8, 10, 11}},
		{text: "", want: nil},
		{text: "0-1\n", want: []int{0, 1}},
		{text: "3-1", isError: true},
		{text: "a", isError: true},
		{text: "1-", isError: true},
	}

	for _, test := range tests {
		got, err := parseCPUList(test.text)
		if test.isError {
			if err == nil {
				t.Errorf("parseCPUList(%q) = %v, want an error", test.text, got)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, test.want) {
			t.Errorf("parseCPUList(%q) = %v, %v, want %v", test.text, got, err, test.want)
		}
	}
}
