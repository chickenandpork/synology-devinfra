# Running an SPK Server as Root on Synology DSM

In order to run a service as root, the Third-Party SPK needs to:

1. provide a file /conf/systemd/pkg-[customname] in the SPK, not inside the package.tgz payload
2. use the "systemd-user-unit" config to cause SynoPkg to copy it to the correct place in systemd.


# In More Detail

On DSM, we have Synology-Authored SPKs, and non-Synology-Authored APKs (ie "Third-party SPKs")

On DSM 7+, only Synology-authored SPKs can directly declare:

```json
{
  "defaults": {
    "run-as": "root"
  }
}
```

Third-party packages must run as the package user:

```json
{
  "defaults": {
    "run-as": "package"
  }
}
```

Privileged operations should use DSM resource workers or Linux capabilities where sufficient.

## Requirement for `UID == 0`

To run the server process with `UID == 0`, deployed form a third-party SPK, it must be launched as a systemd system service rather than as the SPK’s normal package process.  It cannot directly use `"run-as": "root"`, but the SPK can deliver a systemd unit that runs as root.

The SPK should provide a unit under:

```text
conf/systemd/pkg-myserver.service
```

The unit must launch the binary as root, either by omitting `User=` or by specifying:

```ini
User=root
```

The server must then be started by systemd/PID 1. The SPK itself remains a non-root package, but the "systemd-user-unit" worker config copies it to the correct location on installation, and removes on removal of the SPK.  For this example, the "myservice" unit file above would be copied to: 

```text
/usr/local/lib/systemd/system/pkg-myserver.service
```

As noted above, direct root-running SPK process is not supported for ordinary third-party packages. Only Synology-authorized packages may use the run-as root privilege directly.

Startup, upgrade, and uninstall behavior should be tested on the target DSM version.

## References

- [Synology DSM 7.2.2 Developer Guide — Breaking Changes](https://help.synology.com/developer-guide/breaking_changes.html)
- [Privilege configuration](https://help.synology.com/developer-guide/privilege/privilege_config.html)
- [Resource acquisition](https://help.synology.com/developer-guide/resource_acquisition/resources.html)
- [Systemd unit packaging](https://help.synology.com/developer-guide/resource_acquisition/systemd_user_unit.html)
- [Supported third-party packages on DSM 7](https://kb.synology.com/en-us/DSM/tutorial/supported_third_party_packages_beta)
