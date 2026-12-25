/* SPDX-License-Identifier: Apache-2.0 */
/*
 * Broadcom's own diagnostic shell on a unix socket, for bring-up.
 *
 * One command per connection to /run/nosd-diag.sock; its output goes to this
 * daemon's log. It exists because a table or a counter read off the running
 * chip settles in a minute what a rebuild and a reboot settle in ten: on the
 * AS7712 it was `show c` that found the access port sending 4,000 pause
 * frames a second, and `l3 intf show` that gave the egress interface table's
 * size.
 *
 * Built only with NOSAIC_DIAGSH, and not for an image anybody deploys: the
 * shell can write any register of the chip.
 */
#ifdef NOSAIC_DIAGSH
#include <errno.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include <unistd.h>
#include <sys/socket.h>
#include <sys/un.h>

#include "appio.h"

extern int sh_process_command(int unit, char *c);
extern void cmdlist_init(void);
extern void *sal_thread_create(char *name, int ss, int prio, void (f)(void *), void *arg);

/* The shell's library names Broadcom's own device layer, which NOSaic's
 * userspace one replaces, and the build stamp its `version` command prints.
 * Nothing the shell is used for here goes through them: they exist so it
 * links. */
void *bde;
int bde_create(void) { return -1; }
const char *_build_release = "nosaic", *_build_user = "nosaic", *_build_host = "nosaic";
const char *_build_date = "", *_build_datestamp = "", *_build_tree = "";

static int diag_unit;

static void diag_listener(void *arg)
{
	int ls = (int)(intptr_t)arg;

	cmdlist_init();
	for (;;) {
		char cmd[512];
		ssize_t n;
		int fd = accept(ls, NULL, NULL);

		if (fd < 0) {
			if (errno == EINTR)
				continue;
			break;
		}
		n = read(fd, cmd, sizeof(cmd) - 1);
		if (n > 0) {
			int rv;

			cmd[n] = 0;
			while (n > 0 && (cmd[n - 1] == '\n' || cmd[n - 1] == ' '))
				cmd[--n] = 0;
			printf("diag> %s\n", cmd);
			rv = sh_process_command(diag_unit, cmd);
			printf("diag< %d\n", rv);
			dprintf(fd, "%d\n", rv);
		}
		close(fd);
	}
}

void nosaic_diagsh_start(int unit)
{
	struct sockaddr_un a;
	int ls = socket(AF_UNIX, SOCK_STREAM, 0);

	if (ls < 0)
		return;
	diag_unit = unit;
	memset(&a, 0, sizeof(a));
	a.sun_family = AF_UNIX;
	snprintf(a.sun_path, sizeof(a.sun_path), "/run/nosd-diag.sock");
	unlink(a.sun_path);
	if (bind(ls, (struct sockaddr *)&a, sizeof(a)) != 0 || listen(ls, 4) != 0) {
		close(ls);
		return;
	}
	/* An SDK thread, not a bare pthread: the shell's commands take SDK
	 * locks and read per-thread state the SDK set up for threads it made.
	 * Run from a pthread, a session of commands left the receive path from
	 * the chip stalled. */
	sal_thread_create("nosaic-diag", 512 * 1024, 50, diag_listener, (void *)(intptr_t)ls);
	printf("diagsh: SDK shell on /run/nosd-diag.sock\n");
}
#else
#include "appio.h"
void nosaic_diagsh_start(int unit) { (void)unit; }
#endif
