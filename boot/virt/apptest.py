#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Hosted applications on the virtual board: the assertions.

Boots the image under QEMU with the test payload as a second disk, logs in
on the console and drives `nosaic app`, twice, to prove what survives a
reboot. Every check names what it proves; the first that fails ends the run
with what the switch actually printed.
"""
import os, re, select, subprocess, sys, time

QEMU, DIR, DISK, PAYLOAD, CONSOLE = sys.argv[1:6]
ANSI = re.compile(r'\x1b\[[0-9;?]*[a-zA-Z]|\r')
passed = 0


class VM:
    def __init__(self):
        self.p = subprocess.Popen(
            [QEMU, '-nographic', '-no-reboot', '-m', '1024', '-smp', '2',
             '-kernel', DIR + '/vmlinuz', '-initrd', DIR + '/initramfs.cpio.gz',
             '-drive', 'file=%s,format=raw,if=virtio' % DISK,
             '-drive', 'file=%s,format=raw,if=virtio,readonly=on' % PAYLOAD,
             '-append', 'console=%s panic=5 loglevel=4 nosaic.slot=a' % CONSOLE],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        os.set_blocking(self.p.stdout.fileno(), False)
        self.buf, self.n = b'', 0
        if self.until(rb'login:', 300) is None:
            sys.exit('FAIL: the image did not reach a login prompt')
        self.send('admin\n')
        time.sleep(3)
        self.until(rb'\$ ', 20)
        self.run('doas mkdir -p /tmp/p; doas tar -xf /dev/vdb -C /tmp/p')

    def send(self, s):
        self.p.stdin.write(s.encode())
        self.p.stdin.flush()

    def until(self, pat, timeout):
        t0 = time.time()
        while time.time() - t0 < timeout:
            if select.select([self.p.stdout], [], [], 0.5)[0]:
                d = self.p.stdout.read()
                if d:
                    self.buf += d
            m = re.search(pat, self.buf)
            if m:
                out, self.buf = self.buf[:m.start()], self.buf[m.end():]
                return out.decode('latin1')
        return None

    def run(self, cmd, timeout=120):
        """What cmd printed, with its exit status as the last line."""
        self.n += 1
        mark = '__M%d__' % self.n
        self.send('%s; echo %s$?\n' % (cmd, mark))
        out = self.until((mark + r'(\d+)\r?\n').encode(), timeout)
        if out is None:
            sys.exit('FAIL: no answer to: ' + cmd)
        return ANSI.sub('', out)

    def off(self):
        self.send('doas poweroff -f\n')
        try:
            self.p.wait(30)
        except subprocess.TimeoutExpired:
            self.p.kill()


def check(what, out, *wants, absent=()):
    global passed
    for w in wants:
        if not re.search(w, out):
            sys.exit('FAIL: %s\n  wanted /%s/ in:\n%s' % (what, w, out))
    for a in absent:
        if re.search(a, out):
            sys.exit('FAIL: %s\n  did not want /%s/ in:\n%s' % (what, a, out))
    passed += 1
    print('  ok  ' + what)


APP = 'doas nosaic app '
print('==> first boot')
vm = VM()
check('the switch reports that it can host applications',
      vm.run(APP + 'env'), r'hosting\s+supported', r'runtime\s+\S*lxc-execute')
check('a manifest with no memory limit is refused',
      vm.run(APP + 'install /tmp/p/nolimit.yml /tmp/p/busybox.tar'), r'limits\.memory is required')
check('an application installs idle',
      vm.run(APP + 'install /tmp/p/probe.yml /tmp/p/busybox.tar; ' + APP + 'list'),
      r'probe 1 installed and idle', r'probe\s+1\s+idle\s+Idle')
check('a second install of the same name is refused',
      vm.run(APP + 'install /tmp/p/probe.yml /tmp/p/busybox.tar'), r'already installed')
check('it starts and is reported active within its limit',
      vm.run(APP + 'start probe; ' + APP + 'list'), r'probe\s+1\s+active\s+Active\s+[\d.]+M\s+32M')
log = vm.run(APP + 'logs probe')
check('it sees nothing of the switch in /run', log, r'run:0')
check('its root filesystem is read-only', log, r'newfile.*Read-only file system')
check('it holds no capability, cannot gain one, and is seccomp filtered',
      log, r'CapEff:0000000000000000', r'NoNewPrivs:1', r'Seccomp:2')
check('with no network grant it has loopback and no port of the switch', log, r'links:lo', absent=(r'swp', r'eth0'))
check('its storage ends at the size it was given', log, r'No space left|3\.\dMB\) copied|4\.0MB\) copied')
check('the storage file is the size the manifest asked for',
      vm.run('doas ls -l /mnt/data/apps/probe/data.img'), r'\s4194304\s')

check('an application granted a socket and the network starts',
      vm.run(APP + 'install /tmp/p/agent.yml /tmp/p/busybox.tar; ' + APP + 'start agent; ' + APP + 'list'),
      r'agent\s+1\s+active\s+Active')
check('it sees the one socket it was granted', vm.run(APP + 'logs agent'), r'nosaicd\.sock')
check('its CPU quota and task limit are the manifest\'s',
      vm.run('doas cat /sys/fs/cgroup/nosaic-apps/agent/cpu.max /sys/fs/cgroup/nosaic-apps/agent/pids.max'),
      r'50000 100000', r'128')
check('it is restarted when it is killed',
      vm.run('doas kill -9 $(doas head -n 1 /sys/fs/cgroup/nosaic-apps/agent/cgroup.procs); sleep 6; ' + APP + 'list'),
      r'agent\s+1\s+active\s+Active\s+\S+\s+32M\s+\d+\s+1\s')
check('an update switches version and keeps it running',
      vm.run(APP + 'update /tmp/p/agent-2.yml /tmp/p/busybox.tar; ' + APP + 'list'),
      r'agent is on version 2', r'agent\s+2\s+active\s+Active')
check('an update that does not start is rolled back and says so',
      vm.run(APP + 'update /tmp/p/agent-broken.yml /tmp/p/busybox.tar; ' + APP + 'list'),
      r'version 3-broken did not start', r'agent is back on version 2', r'agent\s+2\s+active\s+Active')
check('the version that failed was removed and the one before the update kept',
      vm.run('doas ls /mnt/data/apps/agent/versions | wc -l'), r'^\s*2\s*$|\n2\n')
check('a rollback returns to the version before the update',
      vm.run(APP + 'rollback agent; ' + APP + 'list'), r'agent is on version 1', r'agent\s+1\s+active\s+Active')

# A management VRF as NOSaic configures one (docs/vrf.md), with an address
# only its table routes to and something answering on it.
vm.run('doas ip link add mgmt type vrf table 1001; doas ip link set mgmt up; doas ip link add d0 type dummy; '
       'doas ip link set d0 master mgmt; doas ip addr add 192.0.2.1/24 dev d0; doas ip link set d0 up; '
       'doas sh -c "echo 1 > /proc/sys/net/ipv4/tcp_l3mdev_accept"; '
       'doas sh -c "(while true; do echo hello-from-mgmt | nc -l -p 9000; done) >/dev/null 2>&1 &"')
check('an application granted the management VRF reaches the management network',
      vm.run(APP + 'install /tmp/p/mgmt.yml /tmp/p/busybox.tar; ' + APP + 'start mgmt; sleep 4; ' + APP + 'logs mgmt; ' + APP + 'list'),
      r'got:hello-from-mgmt', r'mgmt\s+1\s+active\s+Active')
check('an application granted only the default VRF does not',
      vm.run(APP + 'install /tmp/p/front.yml /tmp/p/busybox.tar; ' + APP + 'start front; sleep 4; ' + APP + 'logs front'),
      r'got:', absent=(r'hello-from-mgmt',))
check('an application granted a VRF the switch does not have is refused its start, by name',
      vm.run(APP + 'install /tmp/p/novrf.yml /tmp/p/busybox.tar; ' + APP + 'start novrf'),
      r'VRF absent does not exist on this switch')
vm.run(APP + 'uninstall mgmt; ' + APP + 'uninstall front; ' + APP + 'uninstall novrf')

check('an application that takes memory without end is ended at its limit',
      # The kernel's own log is the evidence: the unit's cgroup, and its
      # counters with it, are made afresh at every restart.
      vm.run(APP + 'install /tmp/p/hog.yml /tmp/p/busybox.tar; ' + APP + 'start hog; sleep 12; '
             'doas dmesg | grep -c "Memory cgroup out of memory: Killed process [0-9]* (tail)"; ' + APP + 'list'),
      r'\n[1-9]\d*\n', r'hog\s+1\s+active\s+\S+\s+\S+\s+32M\s+\d+\s+[1-9]',
      r'agent\s+1\s+active\s+Active', r'probe\s+1\s+active\s+Active')
check('stop leaves it idle and requested idle',
      vm.run(APP + 'stop hog; ' + APP + 'list'), r'hog\s+1\s+idle\s+Idle')
check('the pool limit is the operator\'s setting, applied at once',
      vm.run(APP + 'pool 64M; doas cat /sys/fs/cgroup/nosaic-apps/memory.max'), r'67108864')
check('a damaged image is refused',
      vm.run('cp /tmp/p/busybox.tar /tmp/bad.tar; printf X | dd of=/tmp/bad.tar bs=1 seek=300000 conv=notrunc 2>/dev/null; '
             + APP + 'update /tmp/p/agent-2.yml /tmp/bad.tar'), r'damaged or was altered')
vm.off()

print('==> second boot')
vm = VM()
check('what was requested active is running again after a reboot, and what was stopped is not',
      vm.run('sleep 8; ' + APP + 'list'),
      r'agent\s+1\s+active\s+Active', r'probe\s+1\s+active\s+Active', r'hog\s+1\s+idle\s+Idle')
check('storage survived the reboot', vm.run(APP + 'logs probe'), r'persisted:yes')
check('the pool setting survived the reboot',
      vm.run('doas cat /sys/fs/cgroup/nosaic-apps/memory.max'), r'67108864')
check('uninstall stops and removes everything',
      vm.run(APP + 'uninstall agent; ' + APP + 'uninstall probe; ' + APP + 'uninstall hog; ' + APP + 'list; '
             'doas ls /mnt/data/apps; mount | grep -c nosaic-apps'),
      r'\npool\n', absent=(r'agent\s+1', r'probe\s+1', r'data\.img'))
vm.off()
print('\nPASS: %d checks' % passed)
