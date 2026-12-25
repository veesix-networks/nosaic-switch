# What a hosted application may ask of the datapath

A [hosted application](apps.md) that runs a control protocol of its own needs
two things from the switch that a monitoring agent does not: the frames of that
protocol, and a way to say where traffic goes. `appio` is the datapath's answer,
on one unix socket, and it is deliberately small. It knows ports, tags, routes
and neighbours. It does not know what the application is.

Status: a proof of concept, on the Tomahawk datapath (`nosd-th`) only, run on an
Edgecore AS7712-32X. The virtual board does not implement it.

## What it offers

| | |
|---|---|
| **Trap** | A class of traffic arriving on a port is copied to the application, with the arrival port and every tag it carried, at no more than a stated rate |
| **Send** | A frame leaves a named port exactly as the application built it |
| **Sub-interface** | A routed interface on a port and an outer VLAN tag, with one inner tag or any |
| **Neighbour** | An address reached with two tags at a MAC the application already knows |
| **Resync** | An application that restarted says what it still wants, and what it does not name is removed |

The traffic classes today are ARP and DHCPv4 addressed to a server. A class is a
match the chip can make, not a protocol the datapath understands: nothing here
parses DHCP.

## Why these, and not something larger

The first user is a BNG's user-plane agent. It would have been one call to give
it a "subscriber". That would put a BNG in the datapath, and a switch operating
system should not have one.

So the agent is given router features and builds its own concept from them. A
subscriber is one neighbour on a sub-interface. Its DHCP is frames the agent is
handed and relays to its own control plane, which is the DHCP server. Its ARP
for the gateway is answered by the agent. NOSaic hears none of those words.

The same four things serve anything else that terminates a protocol on tagged
access ports.

## A sub-interface with any inner tag

```
S swp1 outer 100 inner 0
```

is what a router calls `dot1q 100 second-dot1q any`: one entry admits every
inner tag behind outer tag 100, and the inner tag is removed before the packet
is routed. Nothing is configured per inner tag.

Each neighbour then says which inner tag reaches it:

```
N swp1 outer 100 inner 207 10.1.1.10 02:00:00:00:00:02
```

On the way out the chip writes both tags back. Neighbours behind the same pair
share one egress interface, which is made on first use and removed with the last
of them.

What "any" gives up: a station on one inner tag is not stopped by the chip from
sending as an address that belongs behind another. A sub-interface with one
inner tag (`inner 207`) matches that tag only.

## The cost of being generic

- **Calls.** A sub-interface is one call when it is configured. After that a
  neighbour is one call, so the rate at which an application can bring
  neighbours up is the rate of that call. It has not been measured. One message
  carries one request; a batch form is the obvious next step if the rate
  matters.
- **Table sizes, on Tomahawk.** About 8,000 egress interfaces, so about 8,000
  distinct tag pairs in use at once, and about 41,000 host routes, so about
  41,000 neighbours. Read off the chip with `l3 intf show` and
  `l3 l3table show`.
- **One client.** One application holds the socket at a time.

## Rules the datapath keeps

- **A trap has a rate.** The chip meters it, and past the rate the copy is not
  made. A trap is a path from the wire to the CPU, and an unmetered one is how a
  single port takes the switch's control plane away: on the AS7712 a loop put
  300,000 trapped frames a second at the daemon and its receive path stayed
  stalled until it was restarted.
- **The router's MAC is pinned in every sub-interface's VLAN.** Otherwise the
  chip learns that MAC from whichever port a frame carrying it as source arrives
  on, and anybody in the VLAN takes the router's address by sending one frame.
- **Adds and removes are idempotent.** An add of what is there changes nothing;
  a remove of what is absent succeeds. A neighbour added again at another MAC or
  tag is replaced in one host-route write, so its address is never unrouted in
  between.
- **State outlives the client.** An application that crashes does not take
  forwarding down with it.

## The wire format

One `SOCK_SEQPACKET` socket at `/run/nosd-app.sock`. Every message is an op
byte, a 16-byte interface name, then the op's fields. Integers are big endian;
an IPv4 address is four bytes in network order.

| To the datapath | Fields | |
|---|---|---|
| `Q` | name | the port's MAC and link; answered with `q` |
| `T` | name, class, rate (u16, packets a second) | trap a class: 1 ARP, 2 DHCPv4 to a server |
| `I` | name, frame | send; a zero source MAC becomes the port's own |
| `S` | name, outer (u16), inner (u16) | add a sub-interface; inner 0 is any |
| `s` | name, outer, inner | remove it; refused while it has neighbours |
| `N` | name, outer, inner, IPv4, MAC | add a neighbour |
| `n` | name, outer, inner, IPv4 | remove it |
| `G`, `g` | | begin and end a resync |
| `H` | name | host mode, below |

| From the datapath | Fields | |
|---|---|---|
| `p` | name, frame | a trapped frame, tags intact |
| `r` | op, result (i32), text | the answer to a request; 0 is success |
| `q` | name, MAC, link | the answer to `Q` |

An application granted the socket in its [manifest](apps.md) reaches it at the
same path inside its container.

## Host mode is for test rigs

`H` puts a port in a mode nobody deploys: every frame arriving on it goes to the
port's Linux interface, and the chip neither switches, routes nor learns from
it. It exists for a rig where the far end of a port's cable is another port of
the same switch, standing in for a separate machine. `subctl host swp2` sets it.

## What is not here

IPv6, counters and policers per neighbour, more than one client, a batch call,
and any datapath but Tomahawk's.
