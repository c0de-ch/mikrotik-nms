// Package installer tests deploy/lxc's shell helpers — the parts of
// install.sh that decide something, such as which net.ipv4.ping_group_range
// to set so the backend's group may open ICMP ping sockets. It has no code of
// its own: its tests run the helpers with bash against temporary files, never
// against the machine's own sysctls.
package installer
