# Collects what the web hosts export. Host files of hosts no longer
# collected (deactivated) are purged; so are those of hosts missing from a
# partial collection, such as web2.cfg during suite 05 (store loss), until
# the next complete one.
class vxmtest::mon {
  file { '/var/tmp/vxm-nagios':
    ensure  => directory,
    recurse => true,
    purge   => true,
  }
  Nagios_host <<| |>>
  Vxmtest::Thing <<| port == 80 |>>
  Vxmtest::Thing <<| tag == 'odd' or (label == 'secret' and title != 'secret-web2') |>>
}
