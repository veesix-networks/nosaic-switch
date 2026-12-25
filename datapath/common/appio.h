/* SPDX-License-Identifier: Apache-2.0 */
#ifndef NOSAIC_APPIO_H
#define NOSAIC_APPIO_H

/* What a hosted application may ask of the datapath, on a unix socket at
 * path: trapped traffic, frames to send, routed sub-interfaces and
 * neighbours. See appio.c and docs/appio.md. */
int nosaic_appio_start(int unit, const char *path);

/* Broadcom's diagnostic shell on a socket, for bring-up. See diagsh.c. */
void nosaic_diagsh_start(int unit);

#endif
