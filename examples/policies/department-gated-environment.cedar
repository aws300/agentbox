// Members of one department may use the "media" environment (for example a custom Runtime v2
// image with ffmpeg); nobody else can create a box in it.
//
// Assumes the issuer maps a claim to the tag "dept" as a set of strings (agentbox.yaml):
//
//   attributes:
//     dept: {claim: departments, type: string_set}
//
// Test hasTag before getTag: a token without the claim has no tag, and reading a missing tag is
// an error, which makes this permit not apply (the request stays denied).
@id("example-dept-media")
permit (
  principal,
  action in [Action::"box:create", Action::"box:stop", Action::"box:exec", Action::"box:files"],
  resource == Environment::"media"
)
when { principal.hasTag("dept") && principal.getTag("dept").contains("d_17") };
