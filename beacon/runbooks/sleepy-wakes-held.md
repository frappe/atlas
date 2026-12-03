# Sleepy VM wakes wait for memory

A Sleepy VM wake on the host waited more than 1 minute, because host memory is short. A held VM stays asleep, and its site does not answer. metald asks the longest-idle awake Sleepy VMs to sleep early to free memory, and tries the wake again on its next pass.

1. Look at the **Memory** chart of the host. Many wakes at the same time can cause a short wait.
2. Check the early sleeps in the alert detail. No early sleeps means that every awake Sleepy VM served a request in the last 30 seconds, so none can sleep.
3. Check that sleepy rebalance moves VMs away: open the **Virtual Machine Migration** list in Atlas Desk and filter on this host as the source.
4. If no host has room, add a sleepy host. You can also drain some VMs to a host with free memory (**Dangerous Actions → Drain Server**, with **Move Only Selected VMs**).
