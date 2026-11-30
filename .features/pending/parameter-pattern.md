Description: Validate workflow parameter values against a regular expression
Authors: [krrrr38](https://github.com/krrrr38)
Component: General
Issues: 13493

Set `pattern` on a parameter in `spec.arguments.parameters` to require that its value matches a regular expression.
The UI shows an error and disables submission while the value does not match, and the server rejects it.
The UI skips patterns that JavaScript cannot compile, such as `(?i)^foo$`, but the server still checks them.
