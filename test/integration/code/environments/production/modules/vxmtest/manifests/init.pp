# Every host exports its ssh host key and collects everyone's (the
# all-export-all-collect pattern), then takes the part its vxm_role external
# fact names.
class vxmtest {
  $certname = $trusted['certname']

  @@sshkey { $certname:
    ensure => present,
    type   => 'ssh-ed25519',
    key    => "AAAAC3NzaC1lZDI1NTE5AAAA${certname}",
    target => '/var/tmp/vxm_known_hosts',
  }
  Sshkey <<| |>>

  case $facts['vxm_role'] {
    'web': { include vxmtest::web }
    'mon': { include vxmtest::mon }
    default: { fail("unknown vxm_role '${facts['vxm_role']}'") }
  }
}
