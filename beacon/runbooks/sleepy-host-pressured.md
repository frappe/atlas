# Sleepy host memory stays full

A sleepy host stayed above 80% memory use for 30 minutes (Medium), or is above 90% (High). Sleepy rebalance moves VMs from a host above 80%, so it found no destination. Wakes on the host can wait for memory, and their sites do not answer.

1. Check the **Hosts running out of capacity** alert. When the sleepy pool is full, add a sleepy host, or turn on **Metal Auto-spawn Config → Enabled** in Atlas Settings.
2. Open the **Virtual Machine Migration** list in Atlas Desk and filter on this host as the source. A failed move shows its error there.
3. Check **Sleepy VM Memory Overcommit Factor** in Atlas Settings. A high factor lets placement put more VMs on each host.
4. Drain some VMs to a host with free memory (**Dangerous Actions → Drain Server**, with **Move Only Selected VMs**) when the host stays above 90%.
