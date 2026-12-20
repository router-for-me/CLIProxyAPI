"""Decision tests for cpa_standby.py and cpa_failover.py: python3 -m unittest discover deploy/standby"""
import asyncio
import json
import time
import unittest

import cpa_failover as fo
import cpa_standby as sb

DEV = {"name": "dev-box", "ip": "100.0.0.1", "lan": "192.168.1.108"}
STUDIO = {"name": "studio-01", "ip": "100.0.0.2"}


def ev(**kw):
    base = {"self_online": True, "online": {}, "home": False, "lan_alive": {}, "witness_online": False,
            "refused_for": {}}
    base.update(kw)
    return base


def verdict(states, above=(DEV,), batt=None, has_config=True, **kw):
    return sb.takeover_verdict(list(above), states, ev(**kw), has_config, batt)


class TakeoverVerdict(unittest.TestCase):
    def test_tailscale_path_broken_but_host_online(self):
        # (a) dev-box up, unreachable from ally-x over Tailscale only; coordination server still sees it.
        ok, why = verdict(["unreachable"], online={DEV["ip"]: True})
        self.assertFalse(ok, why)

    def test_dev_box_tailscaled_dead_but_alive_on_lan(self):
        # (a) dev-box's tailscaled is down (offline on the tailnet) but the host and its proxy may run.
        ok, why = verdict(["unreachable"], online={DEV["ip"]: False}, home=True,
                          lan_alive={DEV["lan"]: True}, witness_online=True)
        self.assertFalse(ok, why)

    def test_home_internet_down_ally_tethered_on_lan(self):
        # (b) ally-x still on home Wi-Fi plus a phone tether: dev-box answers ping, so it is only isolated.
        ok, why = verdict(["unreachable"], online={DEV["ip"]: False}, home=True, lan_alive={DEV["lan"]: True})
        self.assertFalse(ok, why)

    def test_home_internet_down_ally_tethered_off_lan(self):
        # (b) ally-x only on the phone: dev-box and every home witness are offline; no proof of death.
        ok, why = verdict(["unreachable"], online={DEV["ip"]: False}, home=False, witness_online=False)
        self.assertFalse(ok, why)

    def test_site_power_loss_router_on_ups(self):
        # (c) router answers (home), dev-box silent on Tailscale and the LAN.
        ok, why = verdict(["unreachable"], online={DEV["ip"]: False}, home=True, lan_alive={DEV["lan"]: False})
        self.assertTrue(ok, why)

    def test_site_power_loss_router_on_ups_without_internet(self):
        # (c) UPS router but no internet: coordination server unreachable, LAN proof still decides.
        ok, why = verdict(["unreachable"], self_online=False, home=True, lan_alive={DEV["lan"]: False})
        self.assertTrue(ok, why)

    def test_away_from_home_dev_box_dead_home_up(self):
        ok, why = verdict(["unreachable"], online={DEV["ip"]: False}, witness_online=True)
        self.assertTrue(ok, why)

    def test_away_from_home_unknown_peer_state(self):
        ok, why = verdict(["unreachable"], self_online=False, witness_online=True)
        self.assertFalse(ok, why)

    def test_refused_needs_grace(self):
        # (d) a booting dev-box refuses connections while its start hooks run.
        self.assertFalse(verdict(["refused"], refused_for={"dev-box": 60})[0])
        self.assertTrue(verdict(["refused"], refused_for={"dev-box": sb.REFUSED_GRACE})[0])

    def test_error_is_alive(self):
        self.assertFalse(verdict(["error"])[0])

    def test_every_node_above_must_be_clear(self):
        ok, _ = verdict(["unreachable", "unreachable"], above=(DEV, STUDIO), home=True,
                        lan_alive={DEV["lan"]: False}, online={STUDIO["ip"]: False}, witness_online=False)
        self.assertFalse(ok)

    def test_low_battery_never_takes_over(self):
        # (e)
        args = dict(online={DEV["ip"]: False}, home=True, lan_alive={DEV["lan"]: False})
        self.assertFalse(verdict(["unreachable"], batt=(sb.BATTERY_LOW, True), **args)[0])
        self.assertTrue(verdict(["unreachable"], batt=(sb.BATTERY_LOW, False), **args)[0])
        self.assertTrue(verdict(["unreachable"], batt=(80, True), **args)[0])

    def test_no_config(self):
        self.assertFalse(verdict(["unreachable"], has_config=False, home=True, lan_alive={DEV["lan"]: False})[0])


class HoldReason(unittest.TestCase):
    def test_holds_when_a_node_above_reappears(self):
        # (d) power returns: dev-box boots (refused) then serves (up).
        self.assertIn("back", sb.hold_reason([DEV], ["unreachable"], ["refused"], None))
        self.assertIn("back", sb.hold_reason([DEV], ["refused"], ["up"], None))
        self.assertIn("back", sb.hold_reason([DEV], ["unreachable"], ["error"], None))

    def test_stays_active_while_nothing_changes(self):
        self.assertEqual("", sb.hold_reason([DEV], ["unreachable"], ["unreachable"], (50, True)))
        self.assertEqual("", sb.hold_reason([DEV], ["refused"], ["unreachable"], None))

    def test_holds_on_critical_battery(self):
        # (e) stop rotating tokens before ally-x dies; they stay on disk for push-back.
        self.assertIn("battery", sb.hold_reason([DEV], ["unreachable"], ["unreachable"],
                                                (sb.BATTERY_CRITICAL, True)))
        self.assertEqual("", sb.hold_reason([DEV], ["unreachable"], ["unreachable"],
                                            (sb.BATTERY_CRITICAL, False)))


class Helpers(unittest.TestCase):
    def test_normalize_mac(self):
        self.assertEqual("d4:00:68:f6:5d:e8", sb.normalize_mac("d4:0:68:f6:5d:e8"))
        self.assertEqual("", sb.normalize_mac("zz"))

    def test_load_state_migrates_old_format(self):
        tmp = sb.STATE_FILE
        try:
            sb.STATE_FILE = sb.Path(self.id().replace(".", "_") + ".json")
            sb.STATE_FILE.write_text(json.dumps({"active": True, "since": 1}))
            self.assertEqual({"active": True, "pending_push": False, "seen": []}, sb.load_state())
        finally:
            sb.STATE_FILE.unlink(missing_ok=True)
            sb.STATE_FILE = tmp


class LanFallback(unittest.TestCase):
    def setUp(self):
        self.saved = sb.probe

    def tearDown(self):
        sb.probe = self.saved

    def test_health_uses_lan_door_when_tailscale_fails(self):
        sb.probe = lambda addr: {"100.0.0.1": "unreachable", "192.168.1.108": "up"}[addr]
        node = dict(DEV)
        self.assertEqual("up", sb.health(node))
        self.assertEqual("http://192.168.1.108:8317", sb.base(node))

    def test_lan_never_downgrades_tailscale_evidence(self):
        sb.probe = lambda addr: {"100.0.0.1": "refused", "192.168.1.108": "unreachable"}[addr]
        node = dict(DEV)
        self.assertEqual("refused", sb.health(node))
        self.assertEqual("http://100.0.0.1:8317", sb.base(node))

    def test_identifies_itself_by_lan_address_without_tailscale(self):
        saved_nodes, saved_ips = sb.nodes, sb.self_ips
        try:
            ally = {"name": "ally-x", "ip": "100.0.0.3", "lan": "127.0.0.1"}
            sb.nodes = lambda: [DEV, ally]
            sb.self_ips = lambda: {"127.0.0.1"}
            me, above, below = sb.split_nodes()
            self.assertEqual(("ally-x", ["dev-box"], []), (me["name"], [n["name"] for n in above], below))
        finally:
            sb.nodes, sb.self_ips = saved_nodes, saved_ips

    def test_is_local(self):
        self.assertTrue(sb.is_local("127.0.0.1"))
        self.assertFalse(sb.is_local("192.0.2.1"))


class ForwarderLanDoor(unittest.TestCase):
    def test_door_relays_lan_address_to_own_proxy(self):
        saved = fo.PORT, fo.load_nodes
        fo.PORT = 18397
        fo.load_nodes = lambda: [{"name": "n", "ip": "127.0.0.5", "lan": "127.0.0.4"},
                                 {"name": "other", "ip": "100.0.0.9", "lan": "192.0.2.4"}]

        async def proxy(r, w):
            await r.readuntil(b"\r\n\r\n")
            w.write(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
            await w.drain()
            w.close()

        async def scenario():
            upstream = await asyncio.start_server(proxy, "127.0.0.5", fo.PORT)
            doors = {}
            loop_task = asyncio.ensure_future(fo.door_loop(doors))
            await asyncio.sleep(0.2)
            r, w = await asyncio.open_connection("127.0.0.4", fo.PORT)
            w.write(b"GET /healthz HTTP/1.1\r\nHost: x\r\n\r\n")
            await w.drain()
            reply = await asyncio.wait_for(r.read(), 5)
            w.close()
            loop_task.cancel()
            for srv in list(doors.values()) + [upstream]:
                srv.close()
            return reply, sorted(doors)

        try:
            reply, doors = asyncio.run(scenario())
        finally:
            fo.PORT, fo.load_nodes = saved
        self.assertTrue(reply.endswith(b"ok"), reply)
        self.assertEqual(["127.0.0.4"], doors)  # never binds another node's address

    def test_upstreams_try_tailscale_then_lan_per_node(self):
        got = fo.upstreams([{"name": "a", "ip": "100.0.0.1", "lan": "192.168.1.2"}, {"name": "b", "ip": "100.0.0.2"}])
        self.assertEqual(["a", "a lan", "b"], [n for _, _, n in got])


class ForwarderNoUpstream(unittest.TestCase):
    def test_fails_fast_with_503(self):
        # 192.0.2.0/24 is TEST-NET-1: connections hang, like an offline Tailscale peer.
        fo.UPSTREAMS = [("192.0.2.1", 8317, "a"), ("192.0.2.2", 8317, "b"), ("127.0.0.1", 1, "c")]
        fo.healthy.clear()

        async def scenario():
            server = await asyncio.start_server(fo.handle, "127.0.0.1", 0)
            port = server.sockets[0].getsockname()[1]
            async with server:
                started = time.monotonic()
                r, w = await asyncio.open_connection("127.0.0.1", port)
                w.write(b"GET /v1/models HTTP/1.1\r\nHost: x\r\n\r\n")
                await w.drain()
                reply = await asyncio.wait_for(r.read(), 10)
                w.close()
                return reply, time.monotonic() - started

        reply, took = asyncio.run(scenario())
        self.assertTrue(reply.startswith(b"HTTP/1.1 503"), reply)
        self.assertIn(b"no CLIProxyAPI node is reachable", reply)
        self.assertLess(took, fo.CONNECT_TIMEOUT + 1.5)


if __name__ == "__main__":
    unittest.main()
