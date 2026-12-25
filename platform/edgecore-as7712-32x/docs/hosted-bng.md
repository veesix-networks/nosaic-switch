# Edgecore AS7712-32X: a hosted application terminating subscribers

What was run on this board on 2026-12-25, with the output it gave. MAC
addresses are shortened to their last octet.

A BNG's user-plane agent (osvbng's, as a proof of concept) ran as a
[hosted application](../../../docs/apps.md) and used [appio](../../../docs/appio.md)
to terminate an IPoE subscriber on a QinQ access port. Its control plane, which
is the DHCP server, ran on another machine and was reached over the management
VRF. NOSaic was told nothing about DHCP or subscribers.

## The rig

Four ports of the one switch, in two looped pairs: `swp1` is the access port
and `swp2`, in host mode in a network namespace, plays the subscriber; `swp3`
is the uplink and `swp4`, in host mode in another namespace, plays the far
side. Both "hosts" are therefore this switch's CPU behind its punt path, which
is where the round-trip times below come from. They are not the chip's.

The circuit is configured once, as outer tag 100 with any inner tag. The
subscriber sends on inner tag 207, which appears nowhere in any configuration.

## The application and what it asked for

```
$ nosaic app list
NAME       VERSION  REQUESTED  STATE   MEMORY  LIMIT  TASKS  RESTARTS  STORAGE  NETWORK   SOCKETS
osvbng-up  poc      active     Active  7.1M    256M   11     0         16M      vrf:mgmt  /run/nosd-app.sock
```

```
datapath log
appio: swp4 (port 62) is in host mode
appio: swp1 traps class 1 at 200 pps
appio: swp1 traps class 2 at 500 pps
appio: resync removed 0 neighbours and 0 sub-interfaces
appio: swp1 sub-interface 100.any
```

One sub-interface for the circuit, and two metered traps. Nothing per
subscriber yet.

## A subscriber comes up

Its DHCP is trapped, relayed by the application to its control plane and
answered there. The control plane's view once it is bound:

```
$ osvbng show subscribers
id                          access-protocol  status       circuit  username           mac-address        ipv4-address  resilience-group  forwarding-me
sess-ac-1@207-02a1c361cb51  IPOE             ESTABLISHED  ac-1     02:xx:xx:xx:xx:51  02:xx:xx:xx:xx:51  10.1.1.10     srg-1             up-switch-1  
```

The application then added one neighbour, with the inner tag the DHCP packet
arrived on. In the chip, read with Broadcom's diagnostic shell:

```
$ l3 l3table show
Unit 0, free L3 table entries: 40955
Entry VRF IP address       Mac Address           INTF MOD PORT    CLASS HIT    H/W Index
1     0    192.0.2.1        00:00:00:00:00:00  100001    0    0         0 y      13132
2     0    10.1.1.10        00:00:00:00:00:00  100002    0    0         0 y      30652
3     0    192.0.2.2        00:00:00:00:00:00  100004    0    0         0 y      33176

$ l3 egress show
Entry  Mac                 Vlan INTF PORT MOD MPLS_LABEL ToCpu Drop RefCount L3MC
100002  02:xx:xx:xx:xx:51  100   32    50    0        -1   no   no    1   no
100003  00:00:00:00:00:00 1003 8191     0    0        -1   no   no    0   no
100004  02:xx:xx:xx:xx:53 1003    2    58    0        -1   no   no    1   no

$ l3 intf show
Free L3INTF entries: 8158
Unit  Intf  VRF Group VLAN    Source Mac     MTU TTL Tunnel InnerVlan  NATRealm
0     0     0     0     1001 02:xx:xx:xx:xx:50  16383 0    0     0     0    
0     2     0     0     1003 02:xx:xx:xx:xx:52  16383 0    0     0     0    
0     32    0     0     100  02:xx:xx:xx:xx:50  1500 0    0     207   0    

$ vlan translate show
u = 0, modid = 0 port = 50, old_vid = 100, new_vid = 100, prio = 0 
soc_counter_sync: counter thread not responding
port: swp1 (port 50) link=1 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=13 tx-err=0 tx-nobuf=0 tx
port: swp2 (port 54) link=1 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=122 tx-err=0 tx-nobuf=0 t
port: swp3 (port 58) link=1 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=21 tx-err=0 tx-nobuf=0 tx
port: swp4 (port 62) link=1 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=64 tx-err=0 tx-nobuf=0 tx
port: swp5 (port 68) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx-
port: swp6 (port 72) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx-
port: swp7 (port 76) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx-
port: swp8 (port 80) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx-
port: swp9 (port 34) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx-
port: swp10 (port 38) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx
port: swp11 (port 42) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx
port: swp12 (port 46) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx
port: swp13 (port 84) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx
port: swp14 (port 88) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx
port: swp15 (port 92) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx
port: swp16 (port 96) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx
port: swp17 (port 102) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 t
port: swp18 (port 106) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 t
port: swp19 (port 110) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 t
port: swp20 (port 114) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 t
port: swp21 (port 17) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx
port: swp22 (port 21) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx
port: swp23 (port 25) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx
port: swp24 (port 29) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx
port: swp25 (port 118) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 t
port: swp26 (port 122) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 t
port: swp27 (port 126) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 t
port: swp28 (port 130) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 t
port: swp29 (port 1) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx-
port: swp30 (port 5) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx-
port: swp31 (port 9) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx-
port: swp32 (port 13) link=0 lb=0 fmax=1522 intf=12 ability=0x7000000 tx-ok=0 tx-err=0 tx-nobuf=0 tx
vlan: swp1 vid 1001 members 0 50 untagged 50  cpu-member=1
vlan: swp2 vid 1002 members 0 54 untagged 54  cpu-member=1
vlan: swp3 vid 1003 members 0 58 untagged 58  cpu-member=1
vlan: swp4 vid 1004 members 0 62 untagged 62  cpu-member=1
vlan: swp5 vid 1005 members 0 68 untagged 68  cpu-member=1
vlan: swp6 vid 1006 members 0 72 untagged 72  cpu-member=1
vlan: swp7 vid 1007 members 0 76 untagged 76  cpu-member=1
vlan: swp8 vid 1008 members 0 80 untagged 80  cpu-member=1
vlan: swp9 vid 1009 members 0 34 untagged 34  cpu-member=1
vlan: swp10 vid 1010 members 0 38 untagged 38  cpu-member=1
vlan: swp11 vid 1011 members 0 42 untagged 42  cpu-member=1
vlan: swp12 vid 1012 members 0 46 untagged 46  cpu-member=1
vlan: swp13 vid 1013 members 0 84 untagged 84  cpu-member=1
vlan: swp14 vid 1014 members 0 88 untagged 88  cpu-member=1
vlan: swp15 vid 1015 members 0 92 untagged 92  cpu-member=1
vlan: swp16 vid 1016 members 0 96 untagged 96  cpu-member=1
vlan: swp17 vid 1017 members 0 102 untagged 102  cpu-member=1
vlan: swp18 vid 1018 members 0 106 untagged 106  cpu-member=1
vlan: swp19 vid 1019 members 0 110 untagged 110  cpu-member=1
vlan: swp20 vid 1020 members 0 114 untagged 114  cpu-member=1
vlan: swp21 vid 1021 members 0 17 untagged 17  cpu-member=1
vlan: swp22 vid 1022 members 0 21 untagged 21  cpu-member=1
vlan: swp23 vid 1023 members 0 25 untagged 25  cpu-member=1
vlan: swp24 vid 1024 members 0 29 untagged 29  cpu-member=1
vlan: swp25 vid 1025 members 0 118 untagged 118  cpu-member=1
vlan: swp26 vid 1026 members 0 122 untagged 122  cpu-member=1
vlan: swp27 vid 1027 members 0 126 untagged 126  cpu-member=1
vlan: swp28 vid 1028 members 0 130 untagged 130  cpu-member=1
vlan: swp29 vid 1029 members 0 1 untagged 1  cpu-member=1
vlan: swp30 vid 1030 members 0 5 untagged 5  cpu-member=1
vlan: swp31 vid 1031 members 0 9 untagged 9  cpu-member=1
vlan: swp32 vid 1032 members 0 13 untagged 13  cpu-member=1
```

Egress interface 32 writes outer tag 100 and inner tag 207, next hop 100002
holds the subscriber's MAC from DHCP, and 10.1.1.10 is a host route to it. The
translation entry is the sub-interface: port 50, outer tag 100, any inner.

## Traffic

Twenty pings from the subscriber to the far side, with the CPU punt counters of
the router's ports read before and after, and a capture at each end:

```
== CPU counters before
PORT   TOCPU-PKT  TOCPU-BYTES  FROMCPU-PKT  FROMCPU-BYTES  TOCPU-DROP  FROMCPU-ERR
swp1   38         3248         12           936            0           0
swp2   0          0            0            0              0           0
swp3   28         2280         18           1300           0           0
--- 192.0.2.2 ping statistics ---
20 packets transmitted, 20 packets received, 0% packet loss
round-trip min/avg/max = 160.694/996.865/2201.296 ms
== CPU counters after
swp1   38         3248         12           936            0           0
swp2   0          0            0            0              0           0
swp3   30         2408         20           1384           0           0
== ARP on the subscriber port (answered by the agent)
02:24:24.629208 02:xx:xx:xx:xx:51 > ff:ff:ff:ff:ff:ff, ethertype 802.1Q (0x8100), length 50: vlan 100, p 0, ethertype 802.1Q (0x8100), vlan 207, p 0, ethertype ARP (0x0806), Request who-has 10.1.1.1 tell 10.1.1.10, 
02:24:24.919251 02:xx:xx:xx:xx:50 > 02:xx:xx:xx:xx:51, ethertype 802.1Q (0x8100), length 64: vlan 100, p 0, ethertype 802.1Q (0x8100), vlan 207, p 0, ethertype ARP (0x0806), Reply 10.1.1.1 is-at 02:xx:xx:xx:xx:50, l
== far side sees
02:24:24.919770 02:xx:xx:xx:xx:52 > 02:xx:xx:xx:xx:53, ethertype IPv4 (0x0800), length 102: 10.1.1.10 > 192.0.2.2: ICMP echo request, id 1896, seq 0, 
== subscriber sees
02:24:25.127885 02:xx:xx:xx:xx:50 > 02:xx:xx:xx:xx:51, ethertype 802.1Q (0x8100), length 110: vlan 100, p 0, ethertype 802.1Q (0x8100), vlan 207, p 0, ethertype IPv4 (0x0800), 192.0.2.2 > 10.1.1.10: ICMP echo reply,
```

- The subscriber's ARP for its gateway left on tags 100 and 207 and was
  answered by the application. The control plane never saw it.
- The far side received the echo request routed (the source MAC is the
  uplink's) and with no tag: the inner tag was removed on the way in.
- The reply reached the subscriber with both tags written back.
- Forty packets crossed `swp1` and its CPU counters did not move. `swp3`'s
  moved by two, which is its own ARP.

The same run repeated after a cold boot of the image this tree builds, with
table DMA polled (see `config/asic.conf`):

```
--- 192.0.2.2 ping statistics ---
20 packets transmitted, 20 packets received, 0% packet loss
round-trip min/avg/max = 15.618/375.752/1263.151 ms
```

`swp1`'s CPU counters read the same before and after, again.

## What this does not show

- The far side is a namespace on a looped port, not a network. No address here
  is routable beyond the rig.
- IPv4 only, one subscriber, no rate measured for bringing subscribers up.
- Forwarding stops while the datapath restarts. Restarted on the running chip
  it served again after about 70 seconds; the application was started again
  with the new socket ([apps](../../../docs/apps.md)) and programmed its
  sub-interface and its subscriber again from its own state.
