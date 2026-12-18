# Hosts running out of capacity

The hosts of one pool use more than 90% of their memory or storage for 1 hour (High). CPU does not count. A pool is the running hosts, out of maintenance and not externally managed, of one kind (sleepy or regular) and one architecture. Placement puts new VMs and moves only in the same pool, so a full pool fails new VMs even when another pool has room.

The alert stays open for 1 day after use drops to 90% or less, so it notifies at most once a day.

1. Read the alert key, such as `sleepy-x86_64-memory`, for the pool and the resource.
2. Look at the **Host Capacity Used** chart of Atlas for the trend.
3. Add a host to the pool. With **Metal Auto-spawn Config → Enabled** in Atlas Settings, Atlas adds a sleepy host only when a VM finds no destination.
4. Move hosts out of maintenance when they are ready.
