# MCPServer development notes

## Root service and DSM privilege policy

MCPServer is the privileged control plane: its running service performs
root-level SPK installs, removals, and system-log reads. Therefore
The long-lived daemon gets root through `conf/systemd/pkg-mcpserver.service`,
registered by `systemd_user_unit` through `resource_config`. The package
privilege remains package-scoped; do not add `run_as_root`, which DSM rejects
for this third-party SPK with install error 319.

```starlark
systemd_user_unit(name = "systemd")
resource_config(name = "rez", resources = [":systemd"])
```

The regression guard is `privilege_does_not_request_invalid_root_test`; do not
reintroduce `run_as_root`. The root requirement is enforced by the systemd unit
and must be verified on DSM by checking the service's effective UID.
