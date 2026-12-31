# puppetdb_query is a PuppetDB query vx-muro does not serve: compiling this
# must fail with vx-muro's refusal.
node default {
  $nodes = puppetdb_query('nodes[certname] {}')
  notify { "nodes: ${nodes}": }
}
