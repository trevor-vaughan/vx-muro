# A resource that exists only to be exported and collected.
define vxmtest::thing (
  Optional[Variant[Integer, String]] $port = undef,
  Optional[Variant[Array[String], String]] $members = undef,
  Optional[Numeric] $weight = undef,
  Optional[Boolean] $enabled = undef,
  Optional[String] $label = undef,
  Optional[Sensitive] $secret = undef,
) {
}
