/* SPDX-License-Identifier: Apache-2.0 */
/*
 * appio: what a hosted application may ask of the datapath (docs/appio.md).
 *
 * The problem: an application hosted on the switch (docs/apps.md) that runs
 * a control protocol of its own needs two things the datapath gave nobody.
 * It needs frames: a class of traffic arriving on a port, with the port and
 * every tag it carried, and a way to send a frame out of a port exactly as
 * built. And it needs to say where traffic goes, in the same terms a router's
 * operator would: a routed sub-interface on a port and an outer VLAN tag, with
 * one inner tag or any, and a neighbour on it whose MAC is already known.
 *
 * That is all there is here, and none of it knows what the application is.
 * A BNG's user-plane agent builds a subscriber out of one sub-interface and
 * one neighbour and answers DHCP from the frames it is handed; this file
 * never hears of either.
 *
 * One SOCK_SEQPACKET unix socket, one client at a time. Every message is an
 * op byte, a 16-byte interface name, then the op's own fields; integers are
 * big endian, an IPv4 address is four bytes in network order.
 *
 *   to nosd    'Q' name                         the port's MAC and link
 *              'T' name class pps(u16)          trap a class of traffic
 *              'I' name frame                   send a frame, as built
 *              'S' name outer(u16) inner(u16)   add a routed sub-interface;
 *                                               inner 0 is any inner tag
 *              's' name outer inner             remove it
 *              'N' name outer inner ip4 mac     add a neighbour reached with
 *                                               these two tags
 *              'n' name outer inner ip4         remove it
 *              'G' / 'g'                        begin / end a resync
 *              'H' name                         host mode (test rigs only)
 *   from nosd  'p' name frame                   a trapped frame
 *              'r' op rv(i32) text              the answer to a request
 *              'q' name mac(6) link(1)          the answer to 'Q'
 *
 * Classes: 1 is ARP, 2 is DHCPv4 to a server (UDP port 67). A class is
 * trapped at pps packets a second and no more: a trap is a path from the
 * wire to the CPU, and unlimited it is how one port takes the switch's
 * control plane away.
 *
 * A sub-interface with any inner tag is the usual one ("dot1q 100
 * second-dot1q any" on a router): one entry admits every inner tag behind an
 * outer one, and each neighbour says which inner tag reaches it, so nothing is
 * configured per inner tag. What that gives up is the binding of a neighbour
 * to its tag on the way in: a station on one inner tag is not stopped by the
 * chip from sending as an address that belongs behind another.
 *
 * Every add of what is there succeeds and changes nothing, and every remove
 * of what is absent succeeds. State outlives the client: an application that
 * restarts sends 'G', adds again everything it wants (nothing is disturbed),
 * and sends 'g', at which whatever it did not add again is removed.
 */
#include <errno.h>
#include <pthread.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include <unistd.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <net/if.h>

#include <bcm/error.h>
#include <bcm/field.h>
#include <bcm/l2.h>
#include <bcm/l3.h>
#include <bcm/pkt.h>
#include <bcm/policer.h>
#include <bcm/port.h>
#include <bcm/rx.h>
#include <bcm/switch.h>
#include <bcm/vlan.h>

#include "appio.h"
#include "tapbridge.h"

#define APP_RX_PRIORITY 200          /* ahead of the tap bridge's 100 */
#define MAX_APORT 16
#define MAX_SUBIF 8192
#define MAX_NEIGH 16384
#define NAMELEN   16

enum { CLASS_ARP = 1, CLASS_DHCP4_SERVER = 2 };

struct aport {
	char          name[NAMELEN];
	int           port;
	int           vlan;           /* the routed port's own service VLAN */
	unsigned char mac[6];
	int           fd;             /* the tap, for host mode */
	int           host;
	int           traps;          /* bit per class */
};

/* A sub-interface is how frames come in: the port, the outer tag and one
 * inner tag, or 0 for any. */
struct subif {
	int used, seen;
	int port, outer, inner;
	int neighbours;
};

/* An egress interface is how frames go out: it writes one outer and one
 * inner tag, so there is one per pair in use, shared by every neighbour
 * behind that pair and gone with the last of them. */
struct eintf {
	int      used;
	int      port, outer, inner;
	bcm_if_t intf;
	int      refs;
};

struct neigh {
	int           used, seen;
	int           sub;            /* index into subifs */
	int           ei;             /* index into eintfs */
	uint32_t      ip;             /* host order */
	unsigned char mac[6];
	bcm_if_t      egr;
};

static int app_unit;
static int cli = -1;
static pthread_mutex_t cli_lock = PTHREAD_MUTEX_INITIALIZER;
static struct aport aports[MAX_APORT];
static int naport;
static struct subif subifs[MAX_SUBIF];
static struct eintf eintfs[MAX_SUBIF];
static struct neigh neighs[MAX_NEIGH];
static int syncing;
static bcm_field_group_t fp_grp = -1;
static unsigned long st_trapped, st_sent, st_host, st_drop;

static struct aport *aport_by_port(int port)
{
	int i;

	for (i = 0; i < naport; i++)
		if (aports[i].port == port)
			return &aports[i];
	return NULL;
}

static struct aport *aport_get(const char *name)
{
	struct aport *a;
	int i;

	for (i = 0; i < naport; i++)
		if (strncmp(aports[i].name, name, NAMELEN) == 0)
			return &aports[i];
	if (naport >= MAX_APORT)
		return NULL;
	a = &aports[naport];
	memset(a, 0, sizeof(*a));
	snprintf(a->name, NAMELEN, "%s", name);
	if (nosaic_tap_lookup(name, &a->port, &a->vlan, a->mac, &a->fd) != 0)
		return NULL;
	naport++;
	return a;
}

/* One ingress filter group: by source port, then EtherType or UDP port. */
static int fp_group(void)
{
	bcm_field_qset_t q;
	int rv;

	if (fp_grp >= 0)
		return 0;
	BCM_FIELD_QSET_INIT(q);
	BCM_FIELD_QSET_ADD(q, bcmFieldQualifyStageIngress);
	BCM_FIELD_QSET_ADD(q, bcmFieldQualifySrcPort);
	BCM_FIELD_QSET_ADD(q, bcmFieldQualifyEtherType);
	BCM_FIELD_QSET_ADD(q, bcmFieldQualifyIpProtocol);
	BCM_FIELD_QSET_ADD(q, bcmFieldQualifyL4DstPort);
	rv = bcm_field_group_create(app_unit, q, 200, &fp_grp);
	if (rv != BCM_E_NONE) {
		fprintf(stderr, "appio: field group: %s\n", bcm_errmsg(rv));
		fp_grp = -1;
		return rv;
	}
	return 0;
}

/*
 * Copy a class of a port's traffic to the CPU, at most pps packets a second.
 * what 0 is everything (host mode). The frame is dropped from the pipeline
 * when drop is set: a DHCP request for a server here is not also flooded.
 *
 * The meter is the point. Without one, 300,000 frames a second of trapped
 * ARP on the AS7712 left the daemon's receive path stalled until it was
 * restarted. A meter that cannot be made is said and the trap is refused.
 * Host mode (pps 0) is the one unmetered copy, and it is a test rig's.
 */
static int fp_trap(int port, int what, int drop, int pps, char *err, size_t n)
{
	bcm_field_entry_t e;
	bcm_policer_config_t pc;
	bcm_policer_t pol;
	int rv;

	if ((rv = fp_group()) != 0) {
		snprintf(err, n, "filter group: %s", bcm_errmsg(rv));
		return rv;
	}
	if ((rv = bcm_field_entry_create(app_unit, fp_grp, &e)) != BCM_E_NONE) {
		snprintf(err, n, "filter entry: %s", bcm_errmsg(rv));
		return rv;
	}
	rv = bcm_field_qualify_SrcPort(app_unit, e, 0, 0xff, port, 0xff);
	if (rv == BCM_E_NONE && what == CLASS_ARP)
		rv = bcm_field_qualify_EtherType(app_unit, e, 0x0806, 0xffff);
	if (rv == BCM_E_NONE && what == CLASS_DHCP4_SERVER) {
		rv = bcm_field_qualify_IpProtocol(app_unit, e, 17, 0xff);
		if (rv == BCM_E_NONE)
			rv = bcm_field_qualify_L4DstPort(app_unit, e, 67, 0xffff);
	}
	if (rv == BCM_E_NONE && pps > 0) {
		/*
		 * Metered: in-rate frames are green and are the only ones
		 * copied. The chip refuses the other way of saying it, a copy
		 * for every frame and a cancel for the red ones ("action
		 * RpCopyToCpuCancel conflicts with existing action"), as the
		 * AS7712 did. A frame past the rate is not copied; whether it
		 * is dropped from the pipeline is the same as for one in rate.
		 */
		bcm_policer_config_t_init(&pc);
		pc.mode = bcmPolicerModeCommitted;
		pc.flags = BCM_POLICER_MODE_PACKETS;
		pc.ckbits_sec = (uint32)pps;
		pc.ckbits_burst = (uint32)(pps < 64 ? 64 : pps);
		rv = bcm_field_action_add(app_unit, e, bcmFieldActionGpCopyToCpu, 0, 0);
		if (rv == BCM_E_NONE && drop)
			rv = bcm_field_action_add(app_unit, e, bcmFieldActionGpDrop, 0, 0);
		if (rv == BCM_E_NONE && drop)
			rv = bcm_field_action_add(app_unit, e, bcmFieldActionRpDrop, 0, 0);
		if (rv == BCM_E_NONE)
			rv = bcm_policer_create(app_unit, &pc, &pol);
		if (rv == BCM_E_NONE)
			rv = bcm_field_entry_policer_attach(app_unit, e, 0, pol);
	} else if (rv == BCM_E_NONE) {
		rv = bcm_field_action_add(app_unit, e, bcmFieldActionCopyToCpu, 0, 0);
		if (rv == BCM_E_NONE && drop)
			rv = bcm_field_action_add(app_unit, e, bcmFieldActionDrop, 0, 0);
	}
	if (rv == BCM_E_NONE)
		rv = bcm_field_entry_install(app_unit, e);
	if (rv != BCM_E_NONE) {
		snprintf(err, n, "trap on port %d class %d at %d pps: %s", port, what, pps, bcm_errmsg(rv));
		bcm_field_entry_destroy(app_unit, e);
	}
	return rv;
}

static void to_client(const struct aport *a, const unsigned char *d, int len)
{
	unsigned char m[1 + NAMELEN + 2048];

	if (len > 2048)
		return;
	m[0] = 'p';
	memset(m + 1, 0, NAMELEN);
	memcpy(m + 1, a->name, strnlen(a->name, NAMELEN));
	memcpy(m + 1 + NAMELEN, d, (size_t)len);
	pthread_mutex_lock(&cli_lock);
	if (cli >= 0 && send(cli, m, (size_t)(1 + NAMELEN + len), MSG_DONTWAIT | MSG_NOSIGNAL) > 0)
		st_trapped++;
	else
		st_drop++;
	pthread_mutex_unlock(&cli_lock);
}

static bcm_rx_t app_rx(int unit, bcm_pkt_t *pkt, void *cookie)
{
	const unsigned char *d = pkt->pkt_data[0].data;
	int len = pkt->tot_len ? (int)pkt->tot_len : (int)pkt->pkt_data[0].len;
	struct aport *a;
	int off = 12, ntag = 0, vid[2] = {0, 0}, et;

	if (len > (int)pkt->pkt_data[0].len)
		len = (int)pkt->pkt_data[0].len;
	a = aport_by_port(pkt->src_port);
	if (a == NULL || len < 18)
		return BCM_RX_NOT_HANDLED;

	while (ntag < 2 && off + 4 < len &&
	       ((d[off] == 0x81 && d[off + 1] == 0x00) ||
		(d[off] == 0x88 && d[off + 1] == 0xa8))) {
		vid[ntag++] = ((d[off + 2] << 8) | d[off + 3]) & 0xfff;
		off += 4;
	}
	et = (d[off] << 8) | d[off + 1];

	if (a->host) {
		/* The chip tags an untagged arrival with the port's own VLAN;
		 * anything else is what was on the wire. */
		if (ntag >= 1 && vid[0] == a->vlan) {
			unsigned char flat[2048];

			if (len - 4 > (int)sizeof(flat))
				return BCM_RX_HANDLED;
			memcpy(flat, d, 12);
			memcpy(flat + 12, d + 16, (size_t)(len - 16));
			if (write(a->fd, flat, (size_t)(len - 4)) < 0)
				st_drop++;
		} else if (write(a->fd, d, (size_t)len) < 0) {
			st_drop++;
		}
		st_host++;
		return BCM_RX_HANDLED;
	}

	if (!a->traps)
		return BCM_RX_NOT_HANDLED;
	/* An untagged frame on the routed port is the switch's own business:
	 * its ARP and its DHCP belong to the kernel behind the tap. */
	if (ntag == 1 && vid[0] == a->vlan)
		return BCM_RX_NOT_HANDLED;

	if ((a->traps & (1 << CLASS_ARP)) && et == 0x0806 && len >= off + 30) {
		to_client(a, d, len);
		return BCM_RX_HANDLED;
	}
	if ((a->traps & (1 << CLASS_DHCP4_SERVER)) && et == 0x0800 &&
	    len >= off + 2 + 28 && d[off + 2 + 9] == 17) {
		int ihl = (d[off + 2] & 0x0f) * 4;
		const unsigned char *u = d + off + 2 + ihl;

		if (u + 4 <= d + len && ((u[2] << 8) | u[3]) == 67) {
			to_client(a, d, len);
			return BCM_RX_HANDLED;
		}
	}
	return BCM_RX_NOT_HANDLED;
}

static int op_trap(struct aport *a, int class, int pps, char *err, size_t n)
{
	int rv;

	if (class != CLASS_ARP && class != CLASS_DHCP4_SERVER) {
		snprintf(err, n, "class %d: 1 is ARP, 2 is DHCPv4 to a server", class);
		return BCM_E_PARAM;
	}
	if (pps <= 0) {
		snprintf(err, n, "a trap needs a rate in packets a second");
		return BCM_E_PARAM;
	}
	if (a->traps & (1 << class))
		return 0;
	rv = fp_trap(a->port, class, class == CLASS_DHCP4_SERVER, pps, err, n);
	if (rv != BCM_E_NONE)
		return rv;
	a->traps |= 1 << class;
	printf("appio: %s traps class %d at %d pps\n", a->name, class, pps);
	return 0;
}

/* Host mode is for a rig where the far end of a port's cable is another
 * port of this same switch, standing in for a separate machine: every frame
 * arriving goes to the port's tap, the chip neither switches nor routes it,
 * and it learns nothing from it. Not a feature anybody deploys. */
static int op_host(struct aport *a, char *err, size_t n)
{
	int rv;

	if (a->host)
		return 0;
	nosaic_tap_set_raw(a->port);
	bcm_port_vlan_member_set(app_unit, a->port, 0);
	bcm_port_learn_set(app_unit, a->port, 0);
	rv = fp_trap(a->port, 0, 1, 0, err, n);
	if (rv != BCM_E_NONE)
		return rv;
	a->host = 1;
	printf("appio: %s (port %d) is in host mode\n", a->name, a->port);
	return 0;
}

static int subif_find(int port, int outer, int inner)
{
	int i;

	for (i = 0; i < MAX_SUBIF; i++)
		if (subifs[i].used && subifs[i].port == port &&
		    subifs[i].outer == outer && subifs[i].inner == inner)
			return i;
	return -1;
}

/*
 * A routed sub-interface: frames arriving on the port with this outer tag,
 * and this inner tag or any, are routed with the inner tag removed.
 */
static int op_subif_add(struct aport *a, int outer, int inner, char *err, size_t n)
{
	bcm_vlan_action_set_t act;
	bcm_l2_addr_t l2;
	bcm_pbmp_t pbm, ubm;
	bcm_gport_t gp;
	struct subif *s = NULL;
	int rv, i;

	if (outer < 2 || outer > 4094 || inner < 0 || inner > 4094 || outer == a->vlan) {
		snprintf(err, n, "tags %d.%d: an outer VLAN that is not the port's own, and an inner one or 0 for any",
			 outer, inner);
		return BCM_E_PARAM;
	}
	if ((i = subif_find(a->port, outer, inner)) >= 0) {
		subifs[i].seen = 1;
		return 0;
	}
	for (i = 0; i < MAX_SUBIF && s == NULL; i++)
		if (!subifs[i].used)
			s = &subifs[i];
	if (s == NULL) {
		snprintf(err, n, "no room for another sub-interface");
		return BCM_E_FULL;
	}

	rv = bcm_vlan_create(app_unit, (bcm_vlan_t)outer);
	if (rv != BCM_E_NONE && rv != BCM_E_EXISTS) {
		snprintf(err, n, "vlan %d: %s", outer, bcm_errmsg(rv));
		return rv;
	}
	BCM_PBMP_CLEAR(pbm);
	BCM_PBMP_CLEAR(ubm);
	BCM_PBMP_PORT_ADD(pbm, a->port);
	rv = bcm_vlan_port_add(app_unit, (bcm_vlan_t)outer, pbm, ubm);
	if (rv != BCM_E_NONE && rv != BCM_E_EXISTS) {
		snprintf(err, n, "vlan %d member: %s", outer, bcm_errmsg(rv));
		return rv;
	}

	/*
	 * The router's MAC in this VLAN belongs to the CPU, statically.
	 * Without it the chip learns that MAC from whichever port a frame
	 * carrying it as source arrives on, and switches frames addressed to
	 * the router out of that port from then on: anybody in the VLAN takes
	 * the router's address by sending one frame. On the AS7712 rig the far
	 * end of the cable was another port of the same chip, its own
	 * transmissions taught it, and a unicast ARP to the router went round
	 * the cable at 300,000 frames a second.
	 */
	bcm_l2_addr_t_init(&l2, a->mac, (bcm_vlan_t)outer);
	l2.flags = BCM_L2_STATIC;
	l2.port = BCM_GPORT_LOCAL_CPU;
	rv = bcm_l2_addr_add(app_unit, &l2);
	if (rv != BCM_E_NONE && rv != BCM_E_EXISTS) {
		snprintf(err, n, "pinning the router MAC in vlan %d: %s", outer, bcm_errmsg(rv));
		return rv;
	}

	/*
	 * Two translation lookups on the port: the first keyed on the port and
	 * both tags, for a sub-interface with one inner tag, and the second on
	 * the port and the outer tag alone, for one with any. The default is a
	 * single lookup on the outer tag with nothing to remove the inner one:
	 * the packet is still routed, since the outer VLAN exists and the
	 * destination MAC is the router's, and it leaves the far side with the
	 * inner tag still on it (seen on the AS7712).
	 */
	rv = bcm_vlan_control_port_set(app_unit, a->port, bcmVlanPortTranslateKeyFirst,
				       bcmVlanTranslateKeyPortDouble);
	if (rv == BCM_E_NONE)
		rv = bcm_vlan_control_port_set(app_unit, a->port, bcmVlanPortTranslateKeySecond,
					       bcmVlanTranslateKeyPortOuter);
	if (rv == BCM_E_NONE)
		rv = bcm_vlan_control_port_set(app_unit, a->port, bcmVlanTranslateIngressEnable, 1);
	if (rv != BCM_E_NONE) {
		snprintf(err, n, "translation on %s: %s", a->name, bcm_errmsg(rv));
		return rv;
	}
	bcm_vlan_action_set_t_init(&act);
	act.new_outer_vlan = (bcm_vlan_t)outer;
	act.dt_outer = bcmVlanActionNone;
	act.dt_inner = bcmVlanActionDelete;
	bcm_port_gport_get(app_unit, a->port, &gp);
	if (inner) {
		rv = bcm_vlan_translate_action_add(app_unit, gp, bcmVlanTranslateKeyPortDouble,
						   (bcm_vlan_t)outer, (bcm_vlan_t)inner, &act);
	} else {
		/*
		 * Matched on the outer tag alone, the entry has to write the
		 * outer tag as well as remove the inner one. Left at "none",
		 * as the entry keyed on both tags has it, the packet is not
		 * routed at all: on the AS7712 nothing reached the far side
		 * until the outer action was "replace".
		 */
		act.dt_outer = bcmVlanActionReplace;
		act.ot_outer = bcmVlanActionReplace;
		rv = bcm_vlan_translate_action_add(app_unit, gp, bcmVlanTranslateKeyPortOuter,
						   (bcm_vlan_t)outer, 0, &act);
	}
	if (rv != BCM_E_NONE && rv != BCM_E_EXISTS) {
		snprintf(err, n, "translate %d.%d: %s", outer, inner, bcm_errmsg(rv));
		return rv;
	}

	s->used = s->seen = 1;
	s->port = a->port;
	s->outer = outer;
	s->inner = inner;
	s->neighbours = 0;
	printf("appio: %s sub-interface %d.%s\n", a->name, outer, inner ? "one inner tag" : "any");
	return 0;
}

/* The egress interface that writes these two tags, made on first use. */
static int eintf_get(struct aport *a, int outer, int inner, char *err, size_t n)
{
	bcm_l3_intf_t intf;
	int i, free_i = -1, rv;

	for (i = 0; i < MAX_SUBIF; i++) {
		if (!eintfs[i].used) {
			if (free_i < 0)
				free_i = i;
			continue;
		}
		if (eintfs[i].port == a->port && eintfs[i].outer == outer && eintfs[i].inner == inner)
			return i;
	}
	if (free_i < 0) {
		snprintf(err, n, "no room for another egress interface");
		return -1;
	}
	bcm_l3_intf_t_init(&intf);
	memcpy(intf.l3a_mac_addr, a->mac, 6);
	intf.l3a_vid = (bcm_vlan_t)outer;
	intf.l3a_inner_vlan = (bcm_vlan_t)inner;
	intf.l3a_intf_flags = BCM_L3_INTF_INNER_VLAN_ADD;
	intf.l3a_mtu = 1500;
	rv = bcm_l3_intf_create(app_unit, &intf);
	if (rv != BCM_E_NONE) {
		snprintf(err, n, "egress interface %d.%d: %s", outer, inner, bcm_errmsg(rv));
		return -1;
	}
	eintfs[free_i].used = 1;
	eintfs[free_i].port = a->port;
	eintfs[free_i].outer = outer;
	eintfs[free_i].inner = inner;
	eintfs[free_i].intf = intf.l3a_intf_id;
	eintfs[free_i].refs = 0;
	return free_i;
}

static void eintf_put(int i)
{
	bcm_l3_intf_t intf;

	if (--eintfs[i].refs > 0)
		return;
	bcm_l3_intf_t_init(&intf);
	intf.l3a_intf_id = eintfs[i].intf;
	bcm_l3_intf_delete(app_unit, &intf);
	eintfs[i].used = 0;
}

static void neigh_remove(struct neigh *g)
{
	bcm_l3_host_t h;

	bcm_l3_host_t_init(&h);
	h.l3a_ip_addr = g->ip;
	bcm_l3_host_delete(app_unit, &h);
	bcm_l3_egress_destroy(app_unit, g->egr);
	eintf_put(g->ei);
	subifs[g->sub].neighbours--;
	g->used = 0;
}

static void subif_remove(struct subif *s)
{
	bcm_gport_t gp;

	bcm_port_gport_get(app_unit, s->port, &gp);
	if (s->inner)
		bcm_vlan_translate_action_delete(app_unit, gp, bcmVlanTranslateKeyPortDouble,
						 (bcm_vlan_t)s->outer, (bcm_vlan_t)s->inner);
	else
		bcm_vlan_translate_action_delete(app_unit, gp, bcmVlanTranslateKeyPortOuter,
						 (bcm_vlan_t)s->outer, 0);
	s->used = 0;
}

static int op_subif_del(struct aport *a, int outer, int inner, char *err, size_t n)
{
	int i = subif_find(a->port, outer, inner);

	if (i < 0)
		return 0;
	if (subifs[i].neighbours > 0) {
		snprintf(err, n, "sub-interface %d.%d still has %d neighbours", outer, inner, subifs[i].neighbours);
		return BCM_E_BUSY;
	}
	subif_remove(&subifs[i]);
	return 0;
}

/* A neighbour: an address reached with these two tags at a MAC the caller
 * already knows, behind the sub-interface that admits them. The chip never
 * resolves it. */
static int op_neigh_add(struct aport *a, int outer, int inner, uint32_t ip,
			const unsigned char *mac, char *err, size_t n)
{
	bcm_l3_egress_t egr;
	bcm_l3_host_t h;
	struct neigh *g = NULL;
	bcm_if_t eg;
	int si, ei, i, rv;

	if (inner < 1 || inner > 4094) {
		snprintf(err, n, "a neighbour is reached with an inner tag, and %d is not one", inner);
		return BCM_E_PARAM;
	}
	if ((si = subif_find(a->port, outer, inner)) < 0 &&
	    (si = subif_find(a->port, outer, 0)) < 0) {
		snprintf(err, n, "no sub-interface on %s admits tags %d.%d", a->name, outer, inner);
		return BCM_E_NOT_FOUND;
	}
	for (i = 0; i < MAX_NEIGH; i++) {
		if (!neighs[i].used) {
			if (g == NULL)
				g = &neighs[i];
			continue;
		}
		if (neighs[i].ip != ip)
			continue;
		if (neighs[i].sub == si && eintfs[neighs[i].ei].outer == outer &&
		    eintfs[neighs[i].ei].inner == inner && memcmp(neighs[i].mac, mac, 6) == 0) {
			neighs[i].seen = 1;
			subifs[si].seen = 1;
			return 0;
		}
		/* The same address somewhere else, or at another MAC: its new
		 * shape replaces the old in one host write, so there is no
		 * moment in which the address is routed nowhere. */
		g = &neighs[i];
		break;
	}
	if (g == NULL) {
		snprintf(err, n, "no room for another neighbour");
		return BCM_E_FULL;
	}

	if ((ei = eintf_get(a, outer, inner, err, n)) < 0)
		return BCM_E_RESOURCE;
	eintfs[ei].refs++;
	bcm_l3_egress_t_init(&egr);
	memcpy(egr.mac_addr, mac, 6);
	egr.intf = eintfs[ei].intf;
	egr.vlan = (bcm_vlan_t)outer;
	egr.port = a->port;
	rv = bcm_l3_egress_create(app_unit, 0, &egr, &eg);
	if (rv != BCM_E_NONE) {
		eintf_put(ei);
		snprintf(err, n, "next hop: %s", bcm_errmsg(rv));
		return rv;
	}
	bcm_l3_host_t_init(&h);
	h.l3a_ip_addr = ip;
	h.l3a_intf = eg;
	if (g->used)
		h.l3a_flags = BCM_L3_REPLACE;
	rv = bcm_l3_host_add(app_unit, &h);
	if (rv != BCM_E_NONE) {
		bcm_l3_egress_destroy(app_unit, eg);
		eintf_put(ei);
		snprintf(err, n, "host route: %s", bcm_errmsg(rv));
		return rv;
	}
	if (g->used) {
		bcm_l3_egress_destroy(app_unit, g->egr);
		eintf_put(g->ei);
		subifs[g->sub].neighbours--;
	}
	g->used = g->seen = 1;
	g->sub = si;
	g->ei = ei;
	subifs[si].seen = 1;
	g->ip = ip;
	g->egr = eg;
	memcpy(g->mac, mac, 6);
	subifs[si].neighbours++;
	return 0;
}

static int op_neigh_del(uint32_t ip)
{
	int i;

	for (i = 0; i < MAX_NEIGH; i++)
		if (neighs[i].used && neighs[i].ip == ip)
			neigh_remove(&neighs[i]);
	return 0;
}

/* End of a resync: what the application did not add again is gone. */
static void sweep(void)
{
	int i, gone_n = 0, gone_s = 0;

	for (i = 0; i < MAX_NEIGH; i++)
		if (neighs[i].used && !neighs[i].seen) {
			neigh_remove(&neighs[i]);
			gone_n++;
		}
	for (i = 0; i < MAX_SUBIF; i++)
		if (subifs[i].used && !subifs[i].seen && subifs[i].neighbours == 0) {
			subif_remove(&subifs[i]);
			gone_s++;
		}
	printf("appio: resync removed %d neighbours and %d sub-interfaces\n", gone_n, gone_s);
}

static void answer(int fd, char op, int rv, const char *text)
{
	unsigned char m[160];
	int32_t v = rv;

	m[0] = 'r';
	m[1] = (unsigned char)op;
	memcpy(m + 2, &v, 4);
	snprintf((char *)m + 6, sizeof(m) - 6, "%s", text);
	send(fd, m, 6 + strlen((char *)m + 6), MSG_NOSIGNAL);
}

static void serve(int fd)
{
	unsigned char m[1 + NAMELEN + 2048];
	char name[NAMELEN + 1], err[140];
	struct aport *a;
	ssize_t n;
	int rv, i;

	while ((n = recv(fd, m, sizeof(m), 0)) > 0) {
		const unsigned char *p = m + 1 + NAMELEN;
		int plen = (int)n - 1 - NAMELEN;

		if (plen < 0)
			continue;
		err[0] = 0;
		if (m[0] == 'G') {
			for (i = 0; i < MAX_NEIGH; i++)
				neighs[i].seen = 0;
			for (i = 0; i < MAX_SUBIF; i++)
				subifs[i].seen = 0;
			syncing = 1;
			answer(fd, 'G', 0, "");
			continue;
		}
		if (m[0] == 'g') {
			if (syncing)
				sweep();
			syncing = 0;
			answer(fd, 'g', 0, "");
			continue;
		}
		memcpy(name, m + 1, NAMELEN);
		name[NAMELEN] = 0;
		a = aport_get(name);
		if (a == NULL) {
			if (m[0] != 'I')
				answer(fd, (char)m[0], BCM_E_NOT_FOUND, "no such port");
			continue;
		}
		rv = BCM_E_PARAM;
		snprintf(err, sizeof(err), "short message");
		switch (m[0]) {
		case 'I': {
			unsigned char *f = m + 1 + NAMELEN;

			/* A zero source is "this port's own": an application
			 * need not learn a port's MAC to send from it. */
			if (plen >= 12 && memcmp(f + 6, "\0\0\0\0\0\0", 6) == 0)
				memcpy(f + 6, a->mac, 6);
			if (plen >= 14 && nosaic_tap_xmit_raw(a->port, a->vlan, f, plen) == 0)
				st_sent++;
			continue;
		}
		case 'Q': {
			unsigned char q[1 + NAMELEN + 7];
			int link = 0;

			bcm_port_link_status_get(app_unit, a->port, &link);
			q[0] = 'q';
			memcpy(q + 1, m + 1, NAMELEN);
			memcpy(q + 1 + NAMELEN, a->mac, 6);
			q[1 + NAMELEN + 6] = link ? 1 : 0;
			send(fd, q, sizeof(q), MSG_NOSIGNAL);
			continue;
		}
		case 'T':
			if (plen >= 3)
				rv = op_trap(a, p[0], (p[1] << 8) | p[2], err, sizeof(err));
			break;
		case 'H':
			rv = op_host(a, err, sizeof(err));
			break;
		case 'S':
		case 's':
			if (plen >= 4) {
				err[0] = 0;
				if (m[0] == 'S')
					rv = op_subif_add(a, (p[0] << 8) | p[1], (p[2] << 8) | p[3], err, sizeof(err));
				else
					rv = op_subif_del(a, (p[0] << 8) | p[1], (p[2] << 8) | p[3], err, sizeof(err));
			}
			break;
		case 'N':
			if (plen >= 14) {
				err[0] = 0;
				rv = op_neigh_add(a, (p[0] << 8) | p[1], (p[2] << 8) | p[3],
						  ((uint32_t)p[4] << 24) | (p[5] << 16) | (p[6] << 8) | p[7],
						  p + 8, err, sizeof(err));
			}
			break;
		case 'n':
			if (plen >= 8) {
				err[0] = 0;
				rv = op_neigh_del(((uint32_t)p[4] << 24) | (p[5] << 16) | (p[6] << 8) | p[7]);
			}
			break;
		default:
			snprintf(err, sizeof(err), "unknown op");
		}
		if (rv == 0)
			err[0] = 0;
		answer(fd, (char)m[0], rv, err);
	}
}

static void *listener(void *arg)
{
	int ls = (int)(intptr_t)arg;

	for (;;) {
		int fd = accept(ls, NULL, NULL);

		if (fd < 0) {
			if (errno == EINTR)
				continue;
			break;
		}
		pthread_mutex_lock(&cli_lock);
		cli = fd;
		pthread_mutex_unlock(&cli_lock);
		printf("appio: client connected\n");
		serve(fd);
		pthread_mutex_lock(&cli_lock);
		cli = -1;
		pthread_mutex_unlock(&cli_lock);
		close(fd);
		syncing = 0;
		printf("appio: client gone (trapped %lu, sent %lu, host %lu, dropped %lu)\n",
		       st_trapped, st_sent, st_host, st_drop);
	}
	return NULL;
}

int nosaic_appio_start(int unit, const char *path)
{
	struct sockaddr_un a;
	pthread_t t;
	int ls, rv;

	app_unit = unit;
	rv = bcm_rx_register(unit, "nosaic-appio", app_rx, APP_RX_PRIORITY, NULL,
			     BCM_RCO_F_ALL_COS);
	if (rv != BCM_E_NONE) {
		fprintf(stderr, "appio: bcm_rx_register: %s\n", bcm_errmsg(rv));
		return -1;
	}
	/* The first frame on a sub-interface nobody has added yet arrives in
	 * a VLAN that does not exist; it is copied to the CPU, where a trap
	 * can see it, rather than dropped unseen. */
	rv = bcm_switch_control_set(unit, bcmSwitchUnknownVlanToCpu, 1);
	if (rv != BCM_E_NONE)
		fprintf(stderr, "appio: UnknownVlanToCpu: %s\n", bcm_errmsg(rv));

	ls = socket(AF_UNIX, SOCK_SEQPACKET, 0);
	if (ls < 0)
		return -1;
	memset(&a, 0, sizeof(a));
	a.sun_family = AF_UNIX;
	snprintf(a.sun_path, sizeof(a.sun_path), "%s", path);
	unlink(path);
	if (bind(ls, (struct sockaddr *)&a, sizeof(a)) != 0 || listen(ls, 1) != 0) {
		fprintf(stderr, "appio: %s: %s\n", path, strerror(errno));
		close(ls);
		return -1;
	}
	pthread_create(&t, NULL, listener, (void *)(intptr_t)ls);
	printf("appio: serving %s\n", path);
	return 0;
}
