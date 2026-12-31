# Stand-in for the nagios_core module's Nagios_host type (not vendored with
# openvox-agent 8): one host definition file per collected host.
define nagios_host (
  String $address,
  String $use,
  String $target_dir = '/var/tmp/vxm-nagios',
) {
  file { "${target_dir}/${title}.cfg":
    content => "define host {\n  host_name ${title}\n  address ${address}\n  use ${use}\n}\n",
  }
}
