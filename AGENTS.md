# Working on vx-muro

## Try it before you say it cannot work

- Never report that something cannot run in this environment until you have
  run the project's own task for it and read the error. Another agent's or an
  earlier report's claim is not evidence; rerun the command.
- When a run fails, look in `scripts/` and `.taskfiles/` for how the project
  handles that case, and try that, before calling it an environment limit.
- When you do report a limit, give the command you ran and its error. Write
  "not run" for anything you did not try.

Known to look impossible inside a container:

- systemd: `task artifacts:systemd` handles nested containers; it needs
  passwordless `sudo`. A hand-made container lacks what the task sets up.
- `task release:snapshot` failing with `mounting an overlay over build context
  directory`: put a `docker` wrapper first on `PATH`, outside the repository,
  that runs `podman --storage-opt overlay.mount_program=/usr/bin/fuse-overlayfs "$@"`.
