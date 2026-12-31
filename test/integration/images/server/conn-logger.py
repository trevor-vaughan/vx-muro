#!/usr/bin/env python3
"""Listen on 127.0.0.1:PORT and append one line per accepted connection to
LOGFILE, then close it. Stands in for a second server_urls entry that must
never be contacted."""

import pathlib
import socket
import sys
import time

port, logfile = int(sys.argv[1]), pathlib.Path(sys.argv[2])
with socket.create_server(("127.0.0.1", port)) as srv:
    while True:
        conn, peer = srv.accept()
        now = time.strftime("%Y-%m-%dT%H:%M:%S")
        with logfile.open("a") as f:
            f.write(f"{now} connection from {peer[0]}:{peer[1]}\n")
        conn.close()
