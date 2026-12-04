#!/usr/bin/env python3
"""In-memory NetworkManager policy routing helper for neko-aggregated.

Applies or clears per-uplink source policy routing tables (201..249) and
routing rules (priority 10201..10249) strictly IN MEMORY via libnm's
Device.reapply_async(), never persisting ephemeral DHCP IPs/gateways into
on-disk /etc/NetworkManager/system-connections profiles and never clobbering
table main's default or subnet routes (uses distinct metric 1000+table and
onlink=true).
"""

import argparse
import socket
import sys

import gi

gi.require_version("NM", "1.0")
from gi.repository import GLib, NM  # noqa: E402

TABLE_MIN = 201
TABLE_MAX = 249
PRIO_MIN = 10201
PRIO_MAX = 10249


def is_neko_route(route) -> bool:
    tv = route.get_attribute("table")
    if tv is None:
        return False
    try:
        tid = tv.get_uint32()
    except Exception:
        return False
    return TABLE_MIN <= tid <= TABLE_MAX


def is_neko_rule(rule) -> bool:
    prio = rule.get_priority()
    tid = rule.get_table()
    return (PRIO_MIN <= prio <= PRIO_MAX) or (TABLE_MIN <= tid <= TABLE_MAX)


def strip_neko_from_setting(setting) -> int:
    if setting is None:
        return 0
    removed = 0
    for i in range(setting.get_num_routes() - 1, -1, -1):
        if is_neko_route(setting.get_route(i)):
            setting.remove_route(i)
            removed += 1
    for i in range(setting.get_num_routing_rules() - 1, -1, -1):
        if is_neko_rule(setting.get_routing_rule(i)):
            setting.remove_routing_rule(i)
            removed += 1
    return removed


def get_applied(dev):
    loop = GLib.MainLoop()
    box = {"res": None, "err": None}

    def cb(d, res):
        try:
            box["res"] = d.get_applied_connection_finish(res)
        except Exception as e:
            box["err"] = e
        loop.quit()

    dev.get_applied_connection_async(0, None, cb)
    loop.run()
    if box["err"] is not None:
        raise box["err"]
    return box["res"]


def reapply(dev, conn, version_id):
    loop = GLib.MainLoop()
    box = {"err": None}

    def cb(d, res):
        try:
            d.reapply_finish(res)
        except Exception as e:
            box["err"] = e
        loop.quit()

    dev.reapply_async(conn, version_id, 0, None, cb)
    loop.run()
    if box["err"] is not None:
        raise box["err"]


def commit_remote(rc):
    loop = GLib.MainLoop()
    box = {"err": None}

    def cb(c, res):
        try:
            c.commit_changes_finish(res)
        except Exception as e:
            box["err"] = e
        loop.quit()

    rc.commit_changes_async(True, None, cb)
    loop.run()
    if box["err"] is not None:
        raise box["err"]


def parse_cidr(cidr: str):
    net, plen = cidr.split("/", 1)
    return net.strip(), int(plen.strip())


def cmd_apply(client, args) -> int:
    if not (TABLE_MIN <= args.table <= TABLE_MAX):
        print(f"invalid table id {args.table}", file=sys.stderr)
        return 2
    dev = client.get_device_by_iface(args.iface)
    if dev is None:
        print(f"device {args.iface} not found", file=sys.stderr)
        return 1

    conn, version_id = get_applied(dev)
    mod = NM.SimpleConnection.new_clone(conn)

    s4 = mod.get_setting_ip4_config()
    if s4 is None:
        s4 = NM.SettingIP4Config.new()
        mod.add_setting(s4)
    s6 = mod.get_setting_ip6_config()
    if s6 is None:
        s6 = NM.SettingIP6Config.new()
        mod.add_setting(s6)

    strip_neko_from_setting(s4)
    strip_neko_from_setting(s6)

    # Distinct metric (1201..1249) guarantees NM never collides with DHCP/RA
    # routes (100/101/600) in table main; onlink=True guarantees the policy
    # table's default route installs cleanly even during DHCP renewal.
    metric = 1000 + args.table
    prio = 10000 + args.table

    if args.v4_ip and args.v4_subnet and args.v4_gw:
        r_def = NM.IPRoute.new(socket.AF_INET, "0.0.0.0", 0, args.v4_gw, metric)
        r_def.set_attribute("table", GLib.Variant("u", args.table))
        r_def.set_attribute("onlink", GLib.Variant("b", True))
        s4.add_route(r_def)

        net4, plen4 = parse_cidr(args.v4_subnet)
        r_sub = NM.IPRoute.new(socket.AF_INET, net4, plen4, None, metric)
        r_sub.set_attribute("table", GLib.Variant("u", args.table))
        s4.add_route(r_sub)

        rule4 = NM.IPRoutingRule.new(socket.AF_INET)
        rule4.set_priority(prio)
        rule4.set_from(args.v4_ip, 32)
        rule4.set_table(args.table)
        s4.add_routing_rule(rule4)

    if args.v6_prefix and args.v6_gw:
        r6_def = NM.IPRoute.new(socket.AF_INET6, "::", 0, args.v6_gw, metric)
        r6_def.set_attribute("table", GLib.Variant("u", args.table))
        s6.add_route(r6_def)

        net6, plen6 = parse_cidr(args.v6_prefix)
        r6_sub = NM.IPRoute.new(socket.AF_INET6, net6, plen6, None, metric)
        r6_sub.set_attribute("table", GLib.Variant("u", args.table))
        s6.add_route(r6_sub)

        rule6 = NM.IPRoutingRule.new(socket.AF_INET6)
        rule6.set_priority(prio)
        rule6.set_from(net6, plen6)
        rule6.set_table(args.table)
        s6.add_routing_rule(rule6)

    reapply(dev, mod, version_id)
    return 0


def cmd_clear(client, args) -> int:
    dev = client.get_device_by_iface(args.iface)
    if dev is None:
        return 0
    conn, version_id = get_applied(dev)
    mod = NM.SimpleConnection.new_clone(conn)
    removed = strip_neko_from_setting(mod.get_setting_ip4_config())
    removed += strip_neko_from_setting(mod.get_setting_ip6_config())
    if removed == 0:
        return 0
    reapply(dev, mod, version_id)
    print(f"cleared {removed} in-memory policy entries on {args.iface}")
    return 0


def cmd_scrub_saved(client, _args) -> int:
    cleaned = []
    for rc in client.get_connections():
        removed = strip_neko_from_setting(rc.get_setting_ip4_config())
        removed += strip_neko_from_setting(rc.get_setting_ip6_config())
        if removed > 0:
            commit_remote(rc)
            cleaned.append(f"{rc.get_id()} ({removed})")
    if cleaned:
        print("scrubbed saved profiles: " + ", ".join(cleaned))
    return 0


def main() -> int:
    p = argparse.ArgumentParser(description="In-memory NM policy routing helper")
    sub = p.add_subparsers(dest="cmd", required=True)

    pa = sub.add_parser("apply")
    pa.add_argument("--iface", required=True)
    pa.add_argument("--table", type=int, required=True)
    pa.add_argument("--v4-ip", default="")
    pa.add_argument("--v4-subnet", default="")
    pa.add_argument("--v4-gw", default="")
    pa.add_argument("--v6-prefix", default="")
    pa.add_argument("--v6-gw", default="")

    pc = sub.add_parser("clear")
    pc.add_argument("--iface", required=True)

    sub.add_parser("scrub-saved")

    args = p.parse_args()
    client = NM.Client.new(None)
    if args.cmd == "apply":
        return cmd_apply(client, args)
    if args.cmd == "clear":
        return cmd_clear(client, args)
    if args.cmd == "scrub-saved":
        return cmd_scrub_saved(client, args)
    return 2


if __name__ == "__main__":
    sys.exit(main())
