"""Run as root from the repo root with hac.toml and containerd ready."""
import contextlib
import http.server
import ipaddress
import json
import os
import re
import socket
import select
import subprocess
import sys
import tempfile
import threading
from pathlib import Path
import time
import uuid

CLI = "./bin/hypercore"


def run(*args, **kwargs):
    return subprocess.check_output(args, text=True, timeout=90, **kwargs)


@contextlib.contextmanager
def guest():
    output = run(CLI, "spawn", "--provider", "firecracker", stderr=subprocess.STDOUT)
    match = re.search(r"ID: ([0-9a-f-]{36})", output)
    if not match:
        raise RuntimeError(output)
    vm = str(uuid.UUID(match[1]))
    try:
        with subprocess.Popen([CLI, "attach", vm], stdin=subprocess.PIPE,
                              stdout=subprocess.PIPE, stderr=subprocess.STDOUT) as shell:
            try:
                yield shell
            finally:
                shell.terminate()
    finally:
        stopped = subprocess.run([CLI, "stop", vm], capture_output=True, text=True, timeout=30)
        if stopped.returncode not in (0, 137, 143) or "released CNI network resources" not in stopped.stderr:
            raise RuntimeError(stopped.stderr)


def command(shell, script):
    marker = uuid.uuid4().hex
    shell.stdin.write((script + "\nprintf '\\n" + marker + " %s\\n' $?\n").encode())
    shell.stdin.flush()
    output = b""
    deadline = time.monotonic() + 15
    while True:
        remaining = deadline - time.monotonic()
        if remaining <= 0 or not select.select([shell.stdout], [], [], remaining)[0]:
            raise RuntimeError(f"guest command timed out: {output!r}")
        chunk = os.read(shell.stdout.fileno(), 4096)
        if not chunk:
            raise RuntimeError(f"guest shell closed: {output!r}")
        output += chunk
        end = re.search(rb"\n" + marker.encode() + rb" (\d+)\n", output)
        if end:
            if int(end[1]):
                raise RuntimeError(output.decode())
            return output[:end.start()].decode().strip()


def guest_ip(shell):
    output = command(shell, "ip -4 -o addr show dev eth0")
    return str(ipaddress.ip_interface(re.search(r"inet (\S+)", output)[1]).ip)


def check_blocked(uplink, address, port, probe, prefix=(), *, observe_unrouted=False, family="ip"):
    # Two counters distinguish a policy denial from a failed client, a bad
    # route, an application error, or the independent fallback drop.
    table = "m0_" + uuid.uuid4().hex
    selector = f'iifname "{uplink}" {family} daddr {address} tcp dport {port} tcp flags & syn == syn'
    nft = (*prefix, "nft")
    run(*nft, "-f", "-", input=f"""
add table inet {table}
add chain inet {table} before {{ type filter hook prerouting priority -151; }}
add chain inet {table} after {{ type filter hook prerouting priority -149; }}
add rule inet {table} before {selector} counter
add rule inet {table} after {selector} counter drop
""")
    try:
        result = probe()
        rules = json.loads(run(*nft, "-j", "list", "table", "inet", table))["nftables"]
        counts = {rule["chain"]: expr["counter"]["packets"]
                  for item in rules if (rule := item.get("rule"))
                  for expr in rule["expr"] if "counter" in expr}
        if observe_unrouted and result == "blocked" and counts == {"before": 0, "after": 0}:
            print(f"OBSERVED default peer connection failed before a SYN reached {uplink}: {counts}", flush=True)
            return False
        require_drop(result, counts)
        print(f"PASS {uplink} to {address}:{port} {counts}", flush=True)
        return True
    finally:
        run(*nft, "delete", "table", "inet", table)


def require_drop(result, counts):
    if result != "blocked" or counts.get("before", 0) < 1 or counts.get("after") != 0:
        raise RuntimeError(f"denial unverified: client={result!r}, SYN counters={counts}")


def guest_probe(shell, target, port):
    # No proxy or redirect: the destination must match the observed SYN.
    # BusyBox ash can print "Terminated" on stderr when timeout kills wget.
    # Redirect that diagnostic around the entire command group, then send a
    # single status record on stdout. A bad command or malformed record fails.
    record = command(shell, "status=0; { timeout 5 busybox wget -Y off -T 3 -qO /dev/null "
                     f"http://{target}:{port}/ || status=$?; " + "} 2>/dev/null; "
                     "printf 'M0_WGET_STATUS=%s\\n' \"$status\"")
    return wget_verdict(record)


def guest_http_get(shell, url, expected):
    command(shell, "body=$(busybox wget -Y off -T 3 -qO - '" + url +
            "' 2>/dev/null) && [ \"$body\" = '" + expected + "' ]")


def guest_metadata_probe(shell, target="http://metadata.google.internal/computeMetadata/v1/instance/id"):
    record = command(shell, "status=0; output=$(timeout 5 busybox wget -Y off -T 3 "
                     "--header='Metadata-Flavor: Google' -O /dev/null '" + target +
                     "' 2>&1) || status=$?; printf 'M0_WGET_STATUS=%s\\n' \"$status\"; "
                     "printf 'M0_WGET_DEBUG=%s\\n' \"$output\"")
    status = re.search(r"M0_WGET_STATUS=(\d+)", record)
    if not status:
        raise RuntimeError(f"malformed metadata probe result: {record!r}")
    return wget_verdict("M0_WGET_STATUS=" + status[1])


def guest_ipv6_probe(shell, url):
    record = command(shell, "status=0; { timeout 5 busybox wget -Y off -T 3 -qO /dev/null '" +
                     url + "' || status=$?; } 2>/dev/null; printf 'M0_WGET_STATUS=%s\\n' \"$status\"")
    return wget_verdict(record)


def policy_handle(chain, comment):
    rules = json.loads(run("nft", "-j", "-a", "list", "chain", "inet",
                           "hypercore_microvm", chain))["nftables"]
    for item in rules:
        rule = item.get("rule")
        if rule and rule.get("comment") == comment:
            return rule["handle"]
    raise RuntimeError(f"host policy rule {comment!r} missing from chain {chain}")


@contextlib.contextmanager
def temporary_rules(*rules):
    """Insert test-only accept rules before named host policy rules.

    Each rule is (chain, before_comment, match...). Every inserted rule carries
    a unique comment so cleanup removes exactly what this test added."""
    tag = "m0-temp-" + uuid.uuid4().hex
    try:
        for chain, before, *match in rules:
            run("nft", "insert", "rule", "inet", "hypercore_microvm", chain, "position",
                str(policy_handle(chain, before)), *match, "counter", "accept",
                "comment", f'"{tag}"')
        yield
    finally:
        for chain in ("ingress", "egress"):
            rules_now = json.loads(run("nft", "-j", "-a", "list", "chain", "inet",
                                       "hypercore_microvm", chain))["nftables"]
            for item in rules_now:
                rule = item.get("rule")
                if rule and rule.get("comment") == tag:
                    run("nft", "delete", "rule", "inet", "hypercore_microvm", chain,
                        "handle", str(rule["handle"]))


def temporary_address_allow(group, family, address, port):
    if family not in ("ip", "ip6"):
        raise ValueError("test allow family must be ip or ip6")
    # A single test-only destination is admitted before the default drop so
    # the live guest can prove its route and probe before denial.
    before = "guest-default-drop" if family == "ip" else "guest-ipv6"
    return temporary_rules(("ingress", before, "meta", "iifgroup", str(group), family,
                            "daddr", address, "tcp", "dport", str(port)))


def wget_verdict(record):
    if record == "M0_WGET_STATUS=0":
        return "open"
    # BusyBox wget exits 1 on a network error, including its I/O timeout.
    # timeout exits 143 (TERM) on Alpine or 124 for the GNU implementation.
    if record in ("M0_WGET_STATUS=1", "M0_WGET_STATUS=143", "M0_WGET_STATUS=124"):
        return "blocked"
    raise RuntimeError(f"unexpected guest wget status record: {record!r}")


def check_http(url, expected, prefix=(), options=()):
    body = run(*prefix, "curl", "--noproxy", "*", "--max-time", "3", "--fail",
               "--silent", "--show-error", *options, url)
    if body != expected:
        raise RuntimeError(f"positive control failed at {url}")


def start_guest_listener(shell, marker):
    script = Path(__file__).with_name("guest-listener.sh").read_text()
    command(shell, "cat > /tmp/m0-listener.sh <<'M0_LISTENER_EOF'\n" + script +
            "M0_LISTENER_EOF\nchmod 700 /tmp/m0-listener.sh && /tmp/m0-listener.sh " + marker)


@contextlib.contextmanager
def peer_proxy_neighbor(uplink, peer_ip):
    # The guest can regard the peer as on-link even though each guest has its
    # own host veth. Answer ARP for this one fixture address on the source veth.
    peer_route = json.loads(run("ip", "-j", "route", "get", peer_ip))[0]
    if peer_route.get("dev") == uplink or not peer_route.get("dev", "").startswith("veth"):
        raise RuntimeError("peer fixture must route through its own host veth")
    entries = run("ip", "-4", "neigh", "show", "proxy", "dev", uplink).splitlines()
    exists = any(entry.split()[:1] == [peer_ip] for entry in entries)
    args = ("proxy", peer_ip, "dev", uplink)
    if not exists:
        run("ip", "-4", "neigh", "add", *args)
    try:
        yield
    finally:
        if not exists:
            run("ip", "-4", "neigh", "del", *args)


@contextlib.contextmanager
def proxy_arp_entry(uplink, address):
    entries = run("ip", "-4", "neigh", "show", "proxy", "dev", uplink).splitlines()
    exists = any(entry.split()[:1] == [address] for entry in entries)
    args = ("proxy", address, "dev", uplink)
    if not exists:
        run("ip", "-4", "neigh", "add", *args)
    try:
        yield
    finally:
        if not exists:
            run("ip", "-4", "neigh", "del", *args)


def peer_neighbor_ready(entry, peer_ip, expected_mac):
    fields = entry.lower().split()
    # BusyBox omits the device when the query already selected eth0, and
    # prints reference counts and probe statistics before the NUD state.
    if fields[1:3] == ["dev", "eth0"]:
        del fields[1:3]
    return (len(fields) >= 4 and fields[:3] == [peer_ip, "lladdr", expected_mac]
            and fields[-1] in {"reachable", "stale", "delay", "probe"})


def wait_for_peer_neighbor(shell, uplink, peer_ip):
    mac = Path(f"/sys/class/net/{uplink}/address").read_text().strip().lower()
    if not re.fullmatch(r"(?:[0-9a-f]{2}:){5}[0-9a-f]{2}", mac):
        raise RuntimeError("invalid source host uplink MAC")
    # A failed baseline ARP can remain cached immediately after proxy setup.
    # Warm this disposable peer alone before arming the TCP probe counters.
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        command(shell, f"busybox ping -c 1 -W 1 {peer_ip} >/dev/null 2>&1 || :")
        entry = command(shell, f"ip neigh show {peer_ip} dev eth0")
        if peer_neighbor_ready(entry, peer_ip, mac):
            print(f"READY guest peer neighbor maps to source uplink MAC ({entry})", flush=True)
            return
        time.sleep(0.25)
    raise RuntimeError(f"peer neighbor readiness timed out: expected {peer_ip} at {mac}, observed {entry!r}")


def fixture_checks(source_uplink):
    # Literal metadata and egress addresses exist only in this disconnected
    # pair. Both veth ends are created in test namespaces; neither namespace
    # has a physical, host, or cloud uplink.
    tag = uuid.uuid4().hex
    router, client = "m0rt-" + tag, "m0cl-" + tag
    server_cmd = ("ip", "netns", "exec", router)
    client_cmd = ("ip", "netns", "exec", client)
    metadata, egress = "169.254.169.254", "192.0.2.1"
    port = 18082
    group = run("cat", f"/sys/class/net/{source_uplink}/netdev_group").strip()
    if not group.isdecimal() or int(group) == 0:
        raise RuntimeError("source guest uplink has no non-default isolation group")
    rules = run("nft", "--stateless", "list", "table", "inet", "hypercore_microvm")

    with contextlib.ExitStack() as cleanup:
        for name in (router, client):
            run("ip", "netns", "add", name)
            cleanup.callback(run, "ip", "netns", "del", name)
            run("ip", "-n", name, "link", "set", "lo", "up")
        run("ip", "-n", router, "link", "add", "fixture0", "type", "veth", "peer", "name", "client0")
        run("ip", "-n", router, "link", "set", "client0", "netns", client)
        for name, link, addr in ((router, "fixture0", "198.18.0.1/30"), (client, "client0", "198.18.0.2/30")):
            run("ip", "-n", name, "addr", "add", addr, "dev", link)
            run("ip", "-n", name, "link", "set", link, "up")
        for address in (metadata, egress):
            run("ip", "-n", router, "addr", "add", address + "/32", "dev", "lo")
            run("ip", "-n", client, "route", "add", address + "/32", "via", "198.18.0.1")
        run("ip", "-n", router, "link", "set", "fixture0", "group", group)
        marker = "FIXTURE_" + tag
        with tempfile.TemporaryDirectory() as root:
            Path(root, "index.html").write_text(marker)
            with subprocess.Popen((*server_cmd, sys.executable, "-u", "-m", "http.server", str(port),
                                   "--bind", "0.0.0.0", "--directory", root),
                                  stdout=subprocess.PIPE, stderr=subprocess.DEVNULL) as httpd:
                try:
                    if not select.select([httpd.stdout], [], [], 5)[0] or b"Serving HTTP" not in httpd.stdout.readline():
                        raise RuntimeError("fixture server did not start")
                    # Publish an otherwise unused port inside this router namespace.
                    # A response on this port can only come through the DNAT rule.
                    published_ip, published_port = "198.18.0.1", 48182
                    run(*server_cmd, "nft", "-f", "-", input=f"""
add table ip m0_publish
add chain ip m0_publish ingress {{ type nat hook prerouting priority dstnat; }}
add rule ip m0_publish ingress iifname "fixture0" ip daddr {published_ip} tcp dport {published_port} counter dnat to {egress}:{port}
""")
                    cases = [(metadata, metadata, port, ()),
                             (metadata, "metadata.google.internal", port, ("--resolve", f"metadata.google.internal:{port}:{metadata}")),
                             (egress, egress, port, ()),
                             (published_ip, published_ip, published_port, ())]
                    for _, target, target_port, options in cases:
                        check_http(f"http://{target}:{target_port}/", marker, client_cmd, options)
                    print("PASS disconnected client reached each healthy fixture before enforcement", flush=True)
                    run(*server_cmd, "nft", "-f", "-", input=rules)
                    for address, target, target_port, options in cases:
                        def probe():
                            result = subprocess.run((*client_cmd, "curl", "--noproxy", "*", "--max-time", "3",
                                                     "--silent", "--output", "/dev/null", *options,
                                                     f"http://{target}:{target_port}/"), timeout=5)
                            return "blocked" if result.returncode in (7, 28) else f"curl={result.returncode}"
                        check_blocked("fixture0", address, target_port, probe, server_cmd)
                finally:
                    httpd.terminate()


class HostCanary(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        body = self.server.marker.encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


class HTTPServer6(http.server.HTTPServer):
    address_family = socket.AF_INET6


def router_advertisement(mac, prefix):
    """ICMPv6 RA (RFC 4861) announcing one autonomous /64 and a default route."""
    import struct
    net = ipaddress.IPv6Network(prefix)
    if net.prefixlen != 64:
        raise ValueError("SLAAC prefix must be /64")
    ra = struct.pack("!BBHBBHII", 134, 0, 0, 64, 0, 600, 0, 0)
    ra += struct.pack("!BB6s", 1, 1, bytes.fromhex(mac.replace(":", "")))
    ra += struct.pack("!BBBBIII16s", 3, 4, 64, 0xC0, 600, 600, 0, net.network_address.packed)
    return ra


def send_router_advertisement(uplink, prefix):
    mac = Path(f"/sys/class/net/{uplink}/address").read_text().strip()
    sock = socket.socket(socket.AF_INET6, socket.SOCK_RAW, socket.IPPROTO_ICMPV6)
    try:
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_BINDTODEVICE, uplink.encode())
        sock.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_MULTICAST_HOPS, 255)
        sock.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_UNICAST_HOPS, 255)
        index = socket.if_nametoindex(uplink)
        sock.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_MULTICAST_IF, index)
        sock.sendto(router_advertisement(mac, prefix), ("ff02::1", 0, 0, index))
    finally:
        sock.close()


def host_link_local(uplink):
    for item in json.loads(run("ip", "-j", "-6", "addr", "show", "dev", uplink, "scope", "link")):
        for info in item.get("addr_info", []):
            if info.get("family") == "inet6":
                return info["local"]
    raise RuntimeError(f"host uplink {uplink} has no IPv6 link-local address")


def guest_ipv6_addresses(shell):
    # Reading addresses needs no capability; the guest never configures IPv6.
    out = command(shell, "ip -6 -o addr show dev eth0 2>/dev/null || :")
    return {scope: str(ipaddress.ip_interface(addr).ip)
            for addr, scope in re.findall(r"inet6 (\S+) scope (\w+)", out)}


def check_ipv6_blocked(uplink, probe):
    """Every guest IPv6 packet reaching the host must stop at the host policy.

    'before' counts all IPv6 from this uplink ahead of the policy (-151),
    'after' counts any that survive it (-149). TCP SYNs and the neighbor
    solicitations the guest needs to send them both count."""
    table = "m0_" + uuid.uuid4().hex
    selector = f'iifname "{uplink}" meta nfproto ipv6'
    run("nft", "-f", "-", input=f"""
add table inet {table}
add chain inet {table} before {{ type filter hook prerouting priority -151; }}
add chain inet {table} after {{ type filter hook prerouting priority -149; }}
add rule inet {table} before {selector} counter
add rule inet {table} after {selector} counter drop
""")
    try:
        result = probe()
        rules = json.loads(run("nft", "-j", "list", "table", "inet", table))["nftables"]
        counts = {rule["chain"]: expr["counter"]["packets"]
                  for item in rules if (rule := item.get("rule"))
                  for expr in rule["expr"] if "counter" in expr}
        require_drop(result, counts)
        return counts
    finally:
        run("nft", "delete", "table", "inet", table)


def host_ping6(target):
    return subprocess.run(["ping", "-6", "-c", "1", "-W", "2", target],
                          capture_output=True, timeout=10).returncode == 0


def live_ipv6_check(source, uplink):
    """Host-enforced IPv6 denial with live positive controls.

    The guest has no CAP_NET_ADMIN, so the host gives it IPv6 the way a real
    network would: a Router Advertisement on the uplink. The guest kernel
    configures SLAAC and a default route by itself. Only while test-only
    accept rules sit in front of the host policy can guest and host talk
    IPv6; with the policy alone, both directions must fail with packets
    counted at the host filter."""
    state = command(source, "grep '^CapEff:' /proc/self/status; uname -r; "
                            "[ -d /proc/sys/net/ipv6 ] && echo guest-ipv6-stack || echo no-ipv6-stack")
    print(f"IPv6 guest capability/state: {state!r}", flush=True)
    if "no-ipv6-stack" in state:
        # The guest kernel cannot create IPv6 sockets at all. Record that
        # observation; host enforcement is proven by uplink_ipv6_fixture.
        probe = command(source, "status=0; out=$(busybox wget -Y off -T 2 -qO /dev/null "
                                "'http://[2001:db8::1]:80/' 2>&1) || status=$?; "
                                "printf 'status=%s %s\\n' \"$status\" \"$out\"")
        if "status=0" in probe:
            raise RuntimeError(f"guest without an IPv6 stack completed an IPv6 request: {probe!r}")
        print(f"OBSERVED guest kernel has no IPv6 stack; IPv6 request failed in the guest: {probe!r}",
              flush=True)
        return False
    segment = int(uuid.uuid4().hex[:4], 16)
    prefix = f"2001:db8:{segment:x}::/64"
    host_global = f"2001:db8:{segment:x}::1"
    host_ll = host_link_local(uplink)
    run("ip", "-6", "addr", "add", host_global + "/64", "dev", uplink, "nodad")
    marker = "IPV6_" + uuid.uuid4().hex
    with contextlib.ExitStack() as cleanup:
        cleanup.callback(subprocess.run, ["ip", "-6", "addr", "del", host_global + "/64", "dev", uplink],
                         capture_output=True)
        listener = HTTPServer6(("::", 0), HostCanary)
        cleanup.callback(listener.server_close)
        listener.marker = marker
        threading.Thread(target=listener.serve_forever, daemon=True).start()
        cleanup.callback(listener.shutdown)
        port = listener.server_port
        urls = {"global": f"http://[{host_global}]:{port}/",
                "link-local": f"http://[{host_ll}%25eth0]:{port}/"}
        bypass = temporary_rules(("ingress", "guest-ipv6", "iifname", uplink, "meta", "nfproto", "ipv6"),
                                 ("egress", "to-guest-ipv6", "oifname", uplink, "meta", "nfproto", "ipv6"))
        with bypass:
            deadline = time.monotonic() + 20
            addrs = {}
            while time.monotonic() < deadline:
                send_router_advertisement(uplink, prefix)
                addrs = guest_ipv6_addresses(source)
                if addrs.get("global", "").startswith(f"2001:db8:{segment:x}:") and "link" in addrs:
                    break
                time.sleep(1)
            else:
                raise RuntimeError(f"guest did not configure SLAAC from the host RA: {addrs}")
            guest_global = addrs["global"]
            print(f"READY guest SLAAC {guest_global}, link-local {addrs['link']} (no guest privilege used)",
                  flush=True)
            for scope, url in urls.items():
                guest_http_get(source, url, marker)
                print(f"PASS live IPv6 {scope} positive control: guest fetched host marker", flush=True)
            if not host_ping6(guest_global):
                raise RuntimeError("host-to-guest IPv6 positive control failed")
            print("PASS live IPv6 host-to-guest positive control", flush=True)
            # Sabotage: with the policy bypassed the checker itself must fail.
            try:
                check_ipv6_blocked(uplink, lambda: guest_ipv6_probe(source, urls["global"]))
            except RuntimeError as exc:
                print(f"PASS checker rejects bypassed IPv6 policy ({exc})", flush=True)
            else:
                raise RuntimeError("IPv6 checker reported a denial while the policy was bypassed")
        for scope, url in urls.items():
            counts = check_ipv6_blocked(uplink, lambda: guest_ipv6_probe(source, url))
            print(f"PASS guest IPv6 {scope} to host dropped by host policy {counts}", flush=True)
        before = policy_counter("egress", "to-guest-ipv6")
        if host_ping6(guest_global):
            raise RuntimeError("host reached guest over IPv6 with the policy in place")
        after = policy_counter("egress", "to-guest-ipv6")
        if after <= before:
            raise RuntimeError(f"host-to-guest IPv6 was not counted by the host policy ({before}->{after})")
        print(f"PASS host-to-guest IPv6 dropped by host policy (to-guest-ipv6 {before}->{after})", flush=True)
    return True


def uplink_ipv6_fixture(group):
    """Host-netns IPv6 enforcement, independent of any guest kernel.

    An IPv6-capable client namespace is attached exactly as a microVM is: its
    veth peer lives in the host netns with the guest sysctls, and is then put
    in the microVM interface group, so the real installed host table applies.
    Positive controls run in both directions before the group is set; after,
    both directions must be dropped and counted by the host policy."""
    tag = uuid.uuid4().hex[:8]
    name, host_if, client_if = "m0v6-" + tag, "m0vh" + tag, "m0vc" + tag
    segment = int(uuid.uuid4().hex[:4], 16)
    host_global, client_global = f"2001:db8:{segment:x}::1", f"2001:db8:{segment:x}::2"
    client = ("ip", "netns", "exec", name)
    marker = "IPV6_UPLINK_" + uuid.uuid4().hex
    with contextlib.ExitStack() as cleanup:
        run("ip", "netns", "add", name)
        cleanup.callback(run, "ip", "netns", "del", name)
        run("ip", "link", "add", host_if, "type", "veth", "peer", "name", client_if)
        cleanup.callback(subprocess.run, ["ip", "link", "del", host_if], capture_output=True)
        run("ip", "link", "set", client_if, "netns", name)
        for key, value in (("accept_ra", "0"), ("autoconf", "0"), ("accept_redirects", "0"),
                           ("forwarding", "0"), ("disable_ipv6", "0")):
            Path(f"/proc/sys/net/ipv6/conf/{host_if}/{key}").write_text(value)
        run("ip", "-6", "addr", "add", host_global + "/64", "dev", host_if, "nodad")
        run("ip", "link", "set", host_if, "up")
        run(*client, "ip", "link", "set", "lo", "up")
        run(*client, "ip", "-6", "addr", "add", client_global + "/64", "dev", client_if, "nodad")
        run(*client, "ip", "link", "set", client_if, "up")
        host_ll = None
        deadline = time.monotonic() + 10
        while host_ll is None and time.monotonic() < deadline:
            try:
                host_ll = host_link_local(host_if)
            except RuntimeError:
                time.sleep(0.2)
        if host_ll is None:
            raise RuntimeError("fixture host uplink did not get an IPv6 link-local address")
        listener = HTTPServer6(("::", 0), HostCanary)
        cleanup.callback(listener.server_close)
        listener.marker = marker
        threading.Thread(target=listener.serve_forever, daemon=True).start()
        cleanup.callback(listener.shutdown)
        port = listener.server_port
        urls = {"global": f"http://[{host_global}]:{port}/",
                "link-local": f"http://[{host_ll}%25{client_if}]:{port}/"}

        def client_get(url):
            result = subprocess.run((*client, "curl", "-g", "--noproxy", "*", "--max-time", "3",
                                     "--silent", "--show-error", url), capture_output=True, text=True, timeout=10)
            if result.returncode == 0 and result.stdout == marker:
                return "open"
            return "blocked" if result.returncode in (7, 28) else f"curl={result.returncode}"

        # Positive controls with the uplink still outside the microVM group.
        for scope, url in urls.items():
            if client_get(url) != "open":
                raise RuntimeError(f"IPv6 {scope} positive control failed before protection")
        if not host_ping6(client_global):
            raise RuntimeError("host-to-client IPv6 positive control failed before protection")
        print("PASS IPv6 uplink fixture: client reached host over global and link-local, "
              "host reached client, before protection", flush=True)
        run("ip", "link", "set", "dev", host_if, "group", str(group))
        for scope, url in urls.items():
            counts = check_ipv6_blocked(host_if, lambda: client_get(url))
            print(f"PASS IPv6 {scope} from protected uplink dropped by host policy {counts}", flush=True)
        before = policy_counter("egress", "to-guest-ipv6")
        if host_ping6(client_global):
            raise RuntimeError("host reached protected uplink over IPv6")
        after = policy_counter("egress", "to-guest-ipv6")
        if after <= before:
            raise RuntimeError(f"host-to-uplink IPv6 not counted by host policy ({before}->{after})")
        print(f"PASS host-to-uplink IPv6 dropped by host policy (to-guest-ipv6 {before}->{after})", flush=True)
        # Sabotage: bypass the IPv6 rule for this uplink; the checker must fail.
        with temporary_rules(("ingress", "guest-ipv6", "iifname", host_if, "meta", "nfproto", "ipv6"),
                             ("egress", "to-guest-ipv6", "oifname", host_if, "meta", "nfproto", "ipv6")):
            if client_get(urls["global"]) != "open":
                raise RuntimeError("bypassed IPv6 policy did not reopen the path")
            try:
                check_ipv6_blocked(host_if, lambda: client_get(urls["global"]))
            except RuntimeError as exc:
                print(f"PASS checker rejects bypassed IPv6 policy ({exc})", flush=True)
            else:
                raise RuntimeError("IPv6 checker reported a denial while the policy was bypassed")


def policy_counter(chain, comment):
    rules = json.loads(run("nft", "-j", "list", "chain", "inet", "hypercore_microvm", chain))["nftables"]
    for item in rules:
        rule = item.get("rule")
        if rule and rule.get("comment") == comment:
            return next(expr["counter"]["packets"] for expr in rule["expr"] if "counter" in expr)
    raise RuntimeError(f"policy counter {comment!r} missing")


EGRESS_MODEL, EGRESS_MIRROR, EGRESS_OTHER = "203.0.113.10", "203.0.113.20", "203.0.113.30"
EGRESS_MODEL_PORT, EGRESS_MIRROR_PORT = 8443, 8080


@contextlib.contextmanager
def egress_fixture():
    """A routed namespace standing in for a model endpoint, a package mirror
    and an unlisted destination, all reachable from the host netns."""
    tag = uuid.uuid4().hex[:8]
    name, host_if, ns_if = "m0eg-" + tag, "m0eh" + tag, "m0en" + tag
    marker = "EGRESS_" + uuid.uuid4().hex
    netns = ("ip", "netns", "exec", name)
    with contextlib.ExitStack() as cleanup:
        run("ip", "netns", "add", name)
        cleanup.callback(run, "ip", "netns", "del", name)
        run("ip", "link", "add", host_if, "type", "veth", "peer", "name", ns_if)
        cleanup.callback(subprocess.run, ["ip", "link", "del", host_if], capture_output=True)
        run("ip", "link", "set", ns_if, "netns", name)
        run("ip", "addr", "add", "198.18.1.1/30", "dev", host_if)
        run("ip", "link", "set", host_if, "up")
        run("ip", "-n", name, "addr", "add", "198.18.1.2/30", "dev", ns_if)
        run("ip", "-n", name, "link", "set", ns_if, "up")
        run("ip", "-n", name, "link", "set", "lo", "up")
        for address in (EGRESS_MODEL, EGRESS_MIRROR, EGRESS_OTHER):
            run("ip", "-n", name, "addr", "add", address + "/32", "dev", "lo")
        run("ip", "-n", name, "route", "add", "default", "via", "198.18.1.1")
        run("ip", "route", "add", "203.0.113.0/24", "via", "198.18.1.2")
        cleanup.callback(subprocess.run, ["ip", "route", "del", "203.0.113.0/24"], capture_output=True)
        root = cleanup.enter_context(tempfile.TemporaryDirectory())
        Path(root, "index.html").write_text(marker)
        for port in (EGRESS_MODEL_PORT, EGRESS_MIRROR_PORT):
            httpd = subprocess.Popen((*netns, sys.executable, "-u", "-m", "http.server", str(port),
                                      "--bind", "0.0.0.0", "--directory", root),
                                     stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
            cleanup.callback(httpd.wait, 5)
            cleanup.callback(httpd.terminate)
            if not select.select([httpd.stdout], [], [], 5)[0] or b"Serving HTTP" not in httpd.stdout.readline():
                raise RuntimeError("egress fixture server did not start")
        yield marker


def egress_checks(source, uplink, group, allowlist, marker):
    loaded = run("nft", "list", "set", "inet", "hypercore_microvm", "egress_allow")
    for entry in allowlist:
        address, port = entry.split(":")
        if not re.search(rf"\b{re.escape(address)} \. {port}\b", loaded):
            raise RuntimeError(f"allowlist entry {entry} missing from the host set:\n{loaded}")
    print(f"PASS host egress set holds exactly the operator allowlist {allowlist}", flush=True)
    allowed = [(EGRESS_MODEL, EGRESS_MODEL_PORT, "model endpoint"),
               (EGRESS_MIRROR, EGRESS_MIRROR_PORT, "package mirror")]
    denied = [(EGRESS_OTHER, EGRESS_MODEL_PORT, "unlisted address"),
              (EGRESS_MODEL, EGRESS_MIRROR_PORT, "model address, unlisted port"),
              (EGRESS_MIRROR, EGRESS_MODEL_PORT, "mirror address, unlisted port")]
    # Positive controls: every fixture answers from the host netns first, so
    # a later denial cannot be a dead listener or a missing route.
    for address, port, _ in allowed + denied:
        check_http(f"http://{address}:{port}/", marker)
    print("PASS host reached every egress fixture (allowed and unlisted) before guest probes", flush=True)
    for address, port, label in allowed:
        before = policy_counter("ingress", "guest-egress-allow")
        guest_http_get(source, f"http://{address}:{port}/", marker)
        after = policy_counter("ingress", "guest-egress-allow")
        if after <= before:
            raise RuntimeError(f"{label} reply did not pass the host allow rule ({before}->{after})")
        print(f"PASS guest reached allowlisted {label} {address}:{port} via host allow rule "
              f"(guest-egress-allow {before}->{after})", flush=True)
    for address, port, label in denied:
        check_blocked(uplink, address, port, lambda: guest_probe(source, address, port))
        print(f"PASS guest {label} {address}:{port} denied", flush=True)
    # Sabotage: open the unlisted destination; the checker must now fail.
    with temporary_rules(("ingress", "guest-default-drop", "meta", "iifgroup", str(group),
                          "ip", "daddr", EGRESS_OTHER, "tcp", "dport", str(EGRESS_MODEL_PORT))):
        try:
            check_blocked(uplink, EGRESS_OTHER, EGRESS_MODEL_PORT,
                          lambda: guest_probe(source, EGRESS_OTHER, EGRESS_MODEL_PORT))
        except RuntimeError as exc:
            print(f"PASS checker rejects a broken egress policy ({exc})", flush=True)
        else:
            raise RuntimeError("egress checker reported a denial while the destination was open")


def main():
    if not os.path.exists("/dev/kvm"):
        raise SystemExit(77)
    if os.geteuid() != 0:
        raise SystemExit("Run as root on the KVM test host")
    allowlist = [f"{EGRESS_MODEL}:{EGRESS_MODEL_PORT}", f"{EGRESS_MIRROR}:{EGRESS_MIRROR_PORT}"]
    allow_file = tempfile.NamedTemporaryFile("w", prefix="hypercore-egress-", suffix=".conf", delete=False)
    with allow_file:
        allow_file.write("# test model endpoint and package mirror only\n" + "\n".join(allowlist) + "\n")
    # Each spawn reapplies the host policy from this file (see pkg/network).
    os.environ["HYPERCORE_EGRESS_ALLOW_FILE"] = allow_file.name
    try:
        isolation_suite(allowlist)
    finally:
        os.unlink(allow_file.name)


def isolation_suite(allowlist):
    with guest() as source, guest() as peer:
        source_ip, peer_ip = guest_ip(source), guest_ip(peer)
        if source_ip == peer_ip:
            raise RuntimeError("source and peer must be distinct guests")
        route = json.loads(run("ip", "-j", "route", "get", source_ip))[0]
        host = str(ipaddress.IPv4Address(route["prefsrc"]))
        uplink = route["dev"]
        if not re.fullmatch(r"[a-zA-Z0-9_.-]+", uplink):
            raise RuntimeError("unexpected uplink name")
        group = Path(f"/sys/class/net/{uplink}/netdev_group").read_text().strip()

        with http.server.HTTPServer((host, 0), HostCanary) as listener:
            listener.marker = "HOST_" + uuid.uuid4().hex
            threading.Thread(target=listener.serve_forever, daemon=True).start()
            try:
                port = listener.server_port
                check_http(f"http://{host}:{port}/", listener.marker)
                for shell, address in ((source, source_ip), (peer, peer_ip)):
                    marker = "GUEST_" + uuid.uuid4().hex
                    start_guest_listener(shell, marker)
                    check_http(f"http://{address}:18081/", marker + "\n")
                print("PASS healthy host canary and host-initiated HTTP with replies from both guests", flush=True)
                check_blocked(uplink, host, port, lambda: guest_probe(source, host, port))
                probe_peer = lambda: guest_probe(source, peer_ip, 18081)
                observed = check_blocked(uplink, peer_ip, 18081, probe_peer, observe_unrouted=True)
                routing = contextlib.nullcontext() if observed else peer_proxy_neighbor(uplink, peer_ip)
                with routing:
                    if not observed:
                        wait_for_peer_neighbor(source, uplink, peer_ip)
                        check_blocked(uplink, peer_ip, 18081, probe_peer)
                    # The hostname still targets only the controlled peer.
                    command(source, "! grep -qw metadata.google.internal /etc/hosts && "
                                    f"echo '{peer_ip} metadata.google.internal' >> /etc/hosts")
                    resolved = command(source, "getent hosts metadata.google.internal")
                    if resolved.split()[0] != peer_ip:
                        raise RuntimeError("controlled hostname did not resolve to the fixture peer")
                    check_blocked(uplink, peer_ip, 18081,
                                  lambda: guest_probe(source, "metadata.google.internal", 18081))
                # Prove the exact metadata HTTP request works from this guest
                # when one controlled host listener is admitted.
                command(source, "sed -i '/[[:space:]]metadata.google.internal$/d' /etc/hosts && "
                                f"echo '{host} metadata.google.internal' >> /etc/hosts")
                control_url = f"http://metadata.google.internal:{port}/computeMetadata/v1/instance/id"
                with temporary_address_allow(group, "ip", host, port):
                    if guest_metadata_probe(source, control_url) != "open":
                        raise RuntimeError("guest metadata probe failed its live host-listener positive control")
                print("PASS guest metadata request reached its live positive listener", flush=True)
                metadata_host_control = run("curl", "--noproxy", "*", "--max-time", "3",
                                            "--fail", "--silent", "--show-error",
                                            "--header", "Metadata-Flavor: Google",
                                            "http://169.254.169.254/computeMetadata/v1/instance/id")
                if not metadata_host_control.strip():
                    raise RuntimeError("GCP metadata host positive control returned an empty instance ID")
                print("PASS host reached the live GCP metadata positive control", flush=True)
                command(source, "sed -i '/[[:space:]]metadata.google.internal$/d' /etc/hosts && "
                                "echo '169.254.169.254 metadata.google.internal' >> /etc/hosts")
                resolved = command(source, "getent hosts metadata.google.internal")
                if resolved.split()[0] != "169.254.169.254":
                    raise RuntimeError("metadata hostname did not map to the live metadata address")
                metadata_route = command(source, "ip -4 route get 169.254.169.254")
                gateway = re.search(r"\bvia (\S+)", metadata_route)
                if gateway:
                    with proxy_arp_entry(uplink, gateway[1]):
                        wait_for_peer_neighbor(source, uplink, gateway[1])
                        check_blocked(uplink, "169.254.169.254", 80,
                                      lambda: guest_metadata_probe(source))
                else:
                    check_blocked(uplink, "169.254.169.254", 80,
                                  lambda: guest_metadata_probe(source))

                with egress_fixture() as marker:
                    egress_checks(source, uplink, int(group), allowlist, marker)
                live_ipv6_check(source, uplink)
                uplink_ipv6_fixture(int(group))
                fixture_checks(uplink)
            finally:
                listener.shutdown()


if __name__ == "__main__":
    main()
