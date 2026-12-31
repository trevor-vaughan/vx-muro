# Exports a monitoring host and the resources the parity replayer's collector
# expressions select between: integer, string, array, float and boolean
# parameters, tags, and a title with brackets, a slash, spaces and Unicode.
class vxmtest::web {
  $certname = $trusted['certname']

  @@nagios_host { $certname:
    address => "${certname}.example.test",
    use     => 'generic-host',
  }

  @@vxmtest::thing { "port-${certname}":
    port    => 80,
    members => ['a', 'b'],
    weight  => 4,
    enabled => true,
    label   => 'web',
    tag     => ['web', 'tier_front'],
  }
  @@vxmtest::thing { "sport-${certname}":
    port    => '80',
    members => ['b', 'a'],
    weight  => 4.0,
    enabled => false,
    label   => 'Web',
  }
  @@vxmtest::thing { "odd [x] /srv/${certname} ü":
    members => 'a',
    label   => 'odd',
    tag     => ['odd'],
  }

  # The terminus deletes sensitive parameters before submitting
  # (redact_sensitive_params); neither value may reach vx-muro's store.
  file { '/var/tmp/vxm-secret':
    content => Sensitive('vxm-local-s3cr3t'),
  }
  @@vxmtest::thing { "secret-${certname}":
    secret => Sensitive('vxm-exported-s3cr3t'),
    label  => 'secret',
  }
}
