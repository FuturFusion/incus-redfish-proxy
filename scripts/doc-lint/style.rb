all
exclude_rule 'MD013'
exclude_rule 'MD022'
exclude_rule 'MD024'
# The DCO text in CONTRIBUTING.md must stay verbatim.
exclude_rule 'MD027'
exclude_rule 'MD031'
exclude_rule 'MD033'
exclude_rule 'MD040'
exclude_rule 'MD041'
exclude_rule 'MD046'
rule 'MD026', :punctuation => '.,;:!'
rule 'MD003', :style => :atx
rule 'MD007', :indent => 3
# Prose refers to the step numbers.
rule 'MD029', :style => :ordered
